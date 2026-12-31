package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/transition"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

// Only a previously accepted answer waiting before its first claim.
// It owns no new admission slot. An uncertain write is never this state.
var errReviewPending = errors.New("pending Counsel reply review")

var errReaderMismatch = errors.New("unconfirmed audience identity")
var errReplyUnconfirmed = errors.New("unconfirmed Counsel reply")

// A member mismatch can justify a new observation, never a smaller roster for
// the group workflow. Resolve only the author here. No group scope, tools,
// attachments, reply quotes or prior messages cross into the new session.
type ReaderQuestion struct {
	ObservedAt                int64
	Key                       conversation.Key
	Version, Revision, Roster string
	Post                      mattermost.Post
	Author                    agentcontract.Principal
	Channel                   mattermost.Channel
}

func (e *Engine) readerQuestion(ctx context.Context, w config.Workflow, key conversation.Key, original mattermost.Post) (ReaderQuestion, error) {
	start := time.Now().Unix()
	var empty ReaderQuestion
	if w.AgentID != "counsel" || w.Access == nil || !w.ParticipantRouting || !w.Access.VerifyAccountCards || w.Access.LocalPolicy() || w.Draining ||
		w.Access.BotID != e.Bot.ID || key.Source != e.SourceID || w.Mattermost.Source(e.Bot.ID) != key.Source || key.Workflow != w.ID || !config.ValidID(original.ID) || !config.ValidID(key.Root) || !config.ValidID(key.Channel) ||
		!slices.Contains(w.IncludeIDs, key.Channel) || w.EffectiveRevision == "" {
		return empty, errReplyUnconfirmed
	}
	ch, err := e.MM.Channel(ctx, key.Channel)
	if err != nil || !ch.ActiveLocal(key.Channel) || !participantGroup(w, ch) || !protectedChannelType(w, ch.Type) {
		return empty, errReplyUnconfirmed
	}
	post, err := e.MM.Post(ctx, original.ID)
	if err != nil || post.ID != original.ID || post.ChannelID != key.Channel || post.Root() != key.Root || post.Type != "" || post.DeleteAt != 0 || post.Props["from_webhook"] != nil ||
		!config.ValidID(post.UserID) || post.UserID == e.Bot.ID || w.Access.ReceiveOnly(post.UserID) ||
		waitingVersion(key, post) != waitingVersion(key, original) || post.CreateAt < w.AdmissionFrom().UnixMilli() ||
		!conversation.AddressesBot(post.Message, w, e.Bot.Username) || len(post.FileIDs) > 0 || post.Props["attachments"] != nil {
		return empty, errReplyUnconfirmed
	}
	ids, err := e.MM.Audience(ctx, key.Channel)
	if err != nil || !slices.Contains(ids, e.Bot.ID) || !slices.Contains(ids, post.UserID) {
		return empty, errReplyUnconfirmed
	}
	// A separate reply still requires a positively confirmed author.
	author, err := e.MM.User(transition.Read{Context: ctx, Channel: key.Channel, Root: key.Root}, post.UserID)
	if err != nil || author.ID != post.UserID || author.IsBot || author.DeleteAt != 0 {
		return empty, errReplyUnconfirmed
	}
	people, err := corporateReaders(w, []string{post.UserID})
	if err != nil || len(people) != 1 || people[0].ID != post.UserID || people[0].BotID != "" {
		return empty, errReplyUnconfirmed
	}
	if err := confirmAccountCards(ctx, w.Access, []string{post.UserID}); err != nil {
		return empty, err
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	post.Props = nil
	ch = mattermost.Channel{ID: ch.ID, Type: ch.Type, TeamID: ch.TeamID}
	return ReaderQuestion{start, key, waitingVersion(key, post), w.EffectiveRevision, attachments.ObjectHash(ids), post, people[0], ch}, nil
}

// Validate a route proposed by the trusted decision. A native D channel must
// have an enabled participant route and exactly two active members. Resolving
// the author through the DM's own binding also prevents identity substitution.
func (e *Engine) verifiedDirect(ctx context.Context, q ReaderQuestion, dm string) error {
	if dm == q.Key.Channel || !config.ValidID(dm) {
		return delivery.ErrBinding
	}
	w, err := e.corporateRoute(dm, "D")
	if err != nil || w == nil || w.ID != q.Key.Workflow || w.AgentID != "counsel" || !w.ParticipantRouting || !w.DirectMessages || w.Draining || w.Access == nil || !w.Access.VerifyAccountCards ||
		w.Access.BotID != e.Bot.ID || w.Access.ReceiveOnly(q.Post.UserID) || w.Mattermost.Source(e.Bot.ID) != e.SourceID {
		return delivery.ErrBinding
	}
	ch, err := e.MM.Channel(ctx, dm)
	if err != nil || !ch.ActiveLocal(dm) || ch.Type != "D" {
		return delivery.ErrBinding
	}
	ids, _, err := e.confirmAudience(transition.Read{Context: ctx, Channel: dm}, *w, conversation.Key{Source: e.SourceID, Workflow: w.ID, Channel: dm})
	if err != nil || len(ids) != 2 || !slices.Contains(ids, e.Bot.ID) || !slices.Contains(ids, q.Post.UserID) {
		return delivery.ErrBinding
	}
	people, err := corporateReaders(*w, ids)
	if err != nil || len(people) != 1 || people[0] != q.Author {
		return delivery.ErrBinding
	}
	return nil
}

type ReplyOutput struct {
	Session, Run, Message, Text string
	AcceptedAt                  time.Time
}

func (q ReaderQuestion) binding() string {
	return "v1:" + attachments.ObjectHash([]any{q.Version, q.Revision, q.Channel.Type, q.Channel.TeamID, q.Author})
}
func (e *Engine) readerAssignment(ctx context.Context, w config.Workflow, q ReaderQuestion, mode, dm string) (agentcontract.Assignment, error) {
	var empty agentcontract.Assignment
	route := agentcontract.Route{Connector: "mattermost", Source: q.Key.Source, Chat: q.Key.Channel, Thread: q.Key.Root, Message: q.Post.ID}
	recipient := agentcontract.Audience{Kind: "public_text", Instance: w.Mattermost.BaseURL, ChannelID: route.Chat, ChannelType: q.Channel.Type}
	switch mode {
	case "public_text":
		if dm != "" {
			return empty, delivery.ErrBinding
		}
	case "author_dm":
		if err := e.verifiedDirect(ctx, q, dm); err != nil {
			return empty, err
		}
		recipient.Kind, recipient.ChannelID, recipient.ChannelType, recipient.Complete = "exact", dm, "D", true
		route.Chat, route.Thread = dm, ""
	default:
		return empty, errReplyUnconfirmed
	}
	// No projected group scope, group readers, files or retained permissions.
	space, ok := w.Access.ScopeContext["policy_space_id"].(string)
	if !ok || space == "" {
		return empty, delivery.ErrBinding
	}
	policy, err := json.Marshal(space)
	if err != nil {
		return empty, err
	}
	a := agentcontract.Assignment{Schema: agentcontract.Version, InvocationID: q.Key.Invocation(q.Post.ID), Agent: "counsel", Author: q.Author, Readers: []agentcontract.Principal{q.Author},
		DeliveryJournal: true, Delivery: route, Audience: recipient, Text: q.Post.Message,
		ProviderContext: map[string]json.RawMessage{"agent_id": json.RawMessage(`"counsel"`), "policy_space_id": policy},
		MattermostReply: &agentcontract.MattermostReply{Mode: mode, OriginChat: q.Key.Channel, OriginThread: q.Key.Root, OriginMessage: q.Post.ID},
		Confirmation:    agentcontract.Confirmation{ObservedAt: time.Now().UTC(), Revision: q.binding()}}
	if err := a.Seal(os.Getenv("ORPHEUS_AUDIENCE_SECRET")); err != nil {
		return empty, errReplyUnconfirmed
	}
	return a, nil
}

// Recheck the exact source even after a restart. No unverified user can
// choose the answer channel, or turn a failed private delivery into a post.
func (e *Engine) verifyReader(ctx context.Context, w config.Workflow, k conversation.Key, a agentcontract.Assignment, out *ReplyOutput) error {
	policy := e.Replies

	r := a.MattermostReply
	if policy == nil || r == nil || a.Agent != w.AgentID || r.OriginChat != k.Channel || r.OriginThread != k.Root || a.Delivery.Source != k.Source ||
		a.InvocationID != k.Invocation(r.OriginMessage) || a.Audience.Instance != w.Mattermost.BaseURL || a.Confirmation.ObservedAt.After(time.Now()) ||
		verifyReaderIdentity(a, out) != nil {
		return delivery.ErrBinding
	}
	src, err := e.MM.Post(ctx, r.OriginMessage)
	if err != nil || src.ID != r.OriginMessage {
		return delivery.ErrBinding
	}
	current, err := e.readerQuestion(ctx, w, k, src)
	if err != nil || current.Author != a.Author || current.binding() != a.Confirmation.Revision || current.Post.Message != a.Text {
		return delivery.ErrBinding
	}
	if r.Mode == "author_dm" {
		if err := e.verifiedDirect(ctx, current, a.Delivery.Chat); err != nil {
			return err
		}
	} else if a.Audience.ChannelType != current.Channel.Type {
		return delivery.ErrBinding
	}
	if err := e.confirmReplyRoute(ctx, a, current, out); err != nil {
		return err
	}
	// The re-observed channel must still be the sole authorized destination.
	mode, dm, err := policy.ChooseReply(ctx, current)
	if err != nil || mode != r.Mode || mode == "author_dm" && dm != a.Delivery.Chat || time.Now().Unix()-current.ObservedAt >= 30 || ctx.Err() != nil {
		return errReplyUnconfirmed
	}
	return nil
}

func (e *Engine) startReader(ctx context.Context, w config.Workflow, k conversation.Key, p pending, policy *ReplyAuthority) error {
	if len(p.TriggerPosts) == 0 || p.Envelope.Report != nil || p.Envelope.SessionRefusal != nil {
		return waitingAudience{errReplyUnconfirmed}
	}
	// Each selected post owns a separate invocation, including within a batch.
	post := p.TriggerPosts[0]
	if !slices.Contains(p.Envelope.TriggerIDs, post.ID) || !slices.Contains(p.Envelope.Versions, conversation.PostVersion(post)) {
		return waitingAudience{errReplyUnconfirmed}
	}
	q, err := e.readerQuestion(ctx, w, k, post)
	if err != nil {
		return waitingAudience{err}
	}
	mode, dm, err := policy.ChooseReply(ctx, q)
	if err != nil {
		return waitingAudience{err}
	}
	a, err := e.readerAssignment(ctx, w, q, mode, dm)
	if err != nil {
		return waitingAudience{err}
	}
	if err := e.verifyReader(ctx, w, k, a, nil); err != nil {
		return waitingAudience{err}
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return waitingAudience{err}
	}
	actor := api.AccessSubject{Namespace: q.Author.Namespace, ID: q.Author.ID}
	env := conversation.Envelope{Schema: 1, SingleReply: true, Kind: "initial", Source: k.Source, Workflow: k.Workflow, Channel: k.Channel, Root: k.Root,
		Revision: w.EffectiveRevision, Anchor: post.ID, TriggerIDs: []string{post.ID}, Versions: []conversation.Version{conversation.PostVersion(post)},
		Render: conversation.NewRender(w), WindowEnd: post.CreateAt, ConnectorInput: w.Access.ConnectorInput,
		AccessContext: &api.AccessContext{Subject: actor, Assignment: new(json.RawMessage(raw)), InvocationID: a.InvocationID, ContextObservedAt: a.Confirmation.ObservedAt,
			ScopeContext: a.ProviderContext, AllowedInputSubjects: new([]api.AccessSubject{})}}
	messages := []conversation.InputMessage{{PostID: post.ID, Text: a.Text, Subject: actor}}
	// A clean session retains the source external key for normal recovery.
	// A lost acceptance response is not a license to send the request again.
	if err := e.confirmCheckedInput(ctx, k, env.TriggerIDs, p.TriggerPosts); err != nil {
		return unsubmittedInput{err}
	}
	got, err := e.API.Submit(ctx, w, env, messages, "", "", "")
	trace := e.trace(k, post.ID)
	if err != nil {
		got = conversation.Accepted{}
		snapshot, readErr := e.API.Snapshot(ctx, k)
		if readErr == nil {
			_, sessions := splitReaderSessions(snapshot.Sessions)
			for _, session := range sessions {
				_, saved, checkErr := readerInput(k, session)
				if checkErr == nil && saved.InvocationID == a.InvocationID && saved.Confirmation.Digest == a.Confirmation.Digest {
					if got.RunID != "" {
						return delivery.ErrConflict
					}
					got.RunID = session.Runs[0].ID
				}
			}
		}
		if got.RunID == "" {
			trace.log("run", "uncertain", "submission_unconfirmed")
			return err
		}
	}
	if got.RunID == "" {
		return delivery.ErrUnconfirmed
	}
	trace.run = got.RunID
	trace.log("run", "started", "core_accepted")
	if e.Notify != nil {
		e.Notify(k)
	}
	return nil
}

// Keep the original snapshot immutable. These sessions are never a source
// for group continuation, including when a previously missing reader returns.
func splitReaderSessions(sessions []conversation.Session) (ordinary, single []conversation.Session) {
	for _, s := range sessions {
		isolated := false
		for _, m := range s.Messages {
			if m.Role != "user" || !conversation.HasMetadata(m.Metadata) {
				continue
			}
			env, _ := conversation.Decode(m.Metadata)
			if env.SingleReply {
				isolated = true
				break
			}
			if access := env.AccessContext; access != nil && access.Assignment != nil {
				var a struct {
					Reply json.RawMessage `json:"mattermost_reply"`
				}
				if json.Unmarshal(*access.Assignment, &a) == nil && len(a.Reply) > 0 && string(a.Reply) != "null" {
					isolated = true
					break
				}
			}
		}
		if isolated {
			single = append(single, s)
		} else {
			ordinary = append(ordinary, s)
		}
	}
	return ordinary, single
}

func readerInput(k conversation.Key, s conversation.Session) (conversation.Envelope, agentcontract.Assignment, error) {
	var empty agentcontract.Assignment
	if s.ExternalKey != k.External() || s.AllowMultipleRuns || len(s.Runs) != 1 || s.Runs[0].SessionID != s.ID || s.LocalFiles {
		return conversation.Envelope{}, empty, delivery.ErrBinding
	}
	env, m, err := initialInput(s, s.Runs[0])
	ac := env.AccessContext
	if err != nil || !env.SingleReply || env.Key() != k || ac == nil || ac.Assignment == nil || env.Report != nil ||
		m.ExternalKey != k.MessageKey(env.Anchor) || !slices.Equal(env.TriggerIDs, []string{env.Anchor}) {
		return env, empty, delivery.ErrBinding
	}
	a, err := agentcontract.Decode(*ac.Assignment)
	if err != nil || a.MattermostReply == nil || a.Delivery.Message != env.Anchor || a.Text != m.Text ||
		a.InvocationID != k.Invocation(env.Anchor) || a.InvocationID != ac.InvocationID || a.Author.ID != ac.Subject.ID || a.Author.Namespace != ac.Subject.Namespace ||
		!ac.ContextObservedAt.Equal(a.Confirmation.ObservedAt) {
		return env, empty, delivery.ErrBinding
	}
	return env, a, nil
}

func (e *Engine) finishReader(ctx context.Context, w config.Workflow, group *delivery.Publisher, s conversation.Session, env conversation.Envelope, a agentcontract.Assignment) error {
	r := s.Runs[0]
	if r.Status != "completed" || r.CancelRequested || r.StopReason != "" || r.Error != "" || r.ErrorMessage != "" || w.Draining {
		return nil
	}
	if len(r.Deliveries) > 1 {
		return delivery.ErrConflict
	}
	if len(r.Deliveries) == 1 && r.Deliveries[0].Status == "confirmed" {
		return nil
	}
	journal, ok := e.API.(delivery.Journal)
	private := a.MattermostReply.Mode == "author_dm"
	if !ok || r.FinalMessageID == "" || s.Hooks.Other || s.Hooks.Before != "" || s.Hooks.After != "" ||
		private && !slices.Equal(s.Services, []string{"kord"}) || !private && len(s.Services) > 0 {
		return delivery.ErrBinding
	}
	out := ReplyOutput{AcceptedAt: r.CreatedAt, Session: s.ID, Run: r.ID, Message: r.FinalMessageID}
	for _, m := range s.Messages {
		if m.ID == out.Message {
			if m.Role != "assistant" || m.RunID != r.ID || m.Kind != "answer" || m.Error != "" || out.Text != "" {
				return delivery.ErrBinding
			}
			out.Text = m.Text
		}
	}
	if out.Text == "" {
		return delivery.ErrUnconfirmed
	}
	check := func(ctx context.Context) error { return e.verifyReader(ctx, w, group.Key, a, &out) }
	if err := check(ctx); err != nil {
		// This check precedes the first claim. A missing author or a
		// mismatched key must hold only this answer, never the thread.
		if len(r.Deliveries) == 0 {
			return errReviewPending
		}
		return err
	}
	dest := group.Key
	dest.Channel, dest.Root = a.Delivery.Chat, a.Delivery.Thread
	parts := delivery.Parts(dest, s.ID, r.ID, out.Message, out.Text, env.Render, nil)
	if len(parts) != 1 || parts[0].Text != out.Text {
		return delivery.ErrBinding
	}
	claim := readerClaim{journal, e, a.Confirmation.Digest, out}
	p := delivery.Publisher{SingleReply: true, MM: e.MM, Journal: claim, Attempts: slices.Clone(r.Deliveries), BotID: e.Bot.ID, Key: dest, BeforeCreate: check, DirectRoot: private}
	if private {
		// Only an ambiguous earlier write can require finding the native receipt.
		if len(r.Deliveries) > 0 {
			if r.CreatedAt.IsZero() {
				return delivery.ErrUnconfirmed
			}
			posts, err := e.MM.Posts(ctx, dest.Channel, r.CreatedAt)
			if err != nil {
				return err
			}
			p.Posts = posts
		}
	} else {
		p.Posts = group.Posts
	}
	if err := p.PublishOnce(ctx, parts[0]); err != nil {
		return err
	}
	if !private {
		group.Posts = p.Posts
	}
	if len(p.Attempts) != 1 || p.Attempts[0].Status != "confirmed" || p.Attempts[0].ReplyID == nil {
		return delivery.ErrUnconfirmed
	}
	// Only a transition observed here, never a repeated snapshot, is a delivery.
	// Correlate with the source question. Do not log the personal channel.
	trace := e.trace(group.Key, env.Anchor)
	trace.run = r.ID
	reply := *p.Attempts[0].ReplyID
	trace.record("delivery", "verified", a.MattermostReply.Mode+"_verified", reply)
	trace.delivered("answer", reply, true, nil)
	return nil
}
