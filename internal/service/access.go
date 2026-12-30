package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/transition"

	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

var errProjectionChanged = errors.New("protected projection configuration changed")

type botOwnership struct {
	BotID config.SubjectID `json:"bot_id"`
	Owner config.SubjectID `json:"owner_user_id"`
}

// projectAccess keeps source identities in the core's input authority and maps
// service identities only into the configured opaque provider fields.
func projectAccess(binding config.Access, audience []string, actor string) (api.AccessScopeContext, []api.AccessSubject, error) {
	var err error
	binding, err = resolveLiveHumans(context.Background(), binding, audience)
	if err != nil {
		return nil, nil, err
	}
	if err := binding.Validate(); err != nil {
		return nil, nil, err
	}
	if len(audience) < 2 || len(audience) > 4096 || actor == binding.BotID {
		return nil, nil, errors.New("invalid protected audience or actor")
	}
	members := slices.Clone(audience)
	slices.Sort(members)
	allowed := make([]api.AccessSubject, 0, len(members))
	readers := make([]json.RawMessage, 0, len(members)-1)
	readerIDs := make(map[string]bool, len(members))
	var owners []botOwnership
	appendReader := func(id config.SubjectID) error {
		raw, err := id.MarshalJSON()
		if err != nil {
			return err
		}
		if !readerIDs[string(raw)] {
			readers = append(readers, raw)
			readerIDs[string(raw)] = true
		}
		return nil
	}
	seen := make(map[string]bool, len(members))
	var missing []string
	for _, id := range members {
		if !config.ValidID(id) || seen[id] {
			return nil, nil, errors.New("invalid protected audience")
		}
		seen[id] = true
		if binding.IsServiceRecipient(id) {
			if actor == id {
				return nil, nil, errors.New("service recipient cannot author inputs")
			}
			continue
		}
		if binding.Peer != nil && id == binding.Peer.ID {
			continue
		}
		if bot := binding.RegisteredBot(id); bot != nil {
			if actor == id {
				return nil, nil, errors.New("receive-only bot cannot author inputs")
			}
			if err := appendReader(bot.OwnerUserID); err != nil {
				return nil, nil, err
			}
			owners = append(owners, botOwnership{bot.BotID, bot.OwnerUserID})
			continue
		}
		allowed = append(allowed, api.AccessSubject{Namespace: binding.Namespace, ID: id})
		if id == binding.BotID || binding.OrdinaryAgentUse {
			continue
		}
		mapped, ok := binding.IdentityProjection.Subjects[id]
		if !ok {
			missing = append(missing, id)
			continue
		}
		if err := appendReader(mapped); err != nil {
			return nil, nil, err
		}
	}
	if !seen[actor] || !seen[binding.BotID] {
		return nil, nil, errors.New("protected actor or bot outside audience")
	}
	if binding.OrdinaryAgentUse {
		return api.AccessScopeContext{}, allowed, nil
	}
	if peer := binding.Peer; peer != nil && (actor == peer.ID || !seen[peer.ID]) {
		return nil, nil, errors.New("protected peer or actor mismatch")
	}
	if len(missing) > 0 {
		return nil, nil, &audienceDenial{code: "identity_unmapped", ids: missing}
	}
	raw, err := json.Marshal(binding.ScopeContext)
	if err != nil {
		return nil, nil, err
	}
	var scope api.AccessScopeContext
	if err := json.Unmarshal(raw, &scope); err != nil {
		return nil, nil, err
	}
	if peer := binding.Peer; peer != nil {
		if actor == peer.ID || !seen[peer.ID] || len(audience) != len(binding.IdentityProjection.Subjects)+2 {
			return nil, nil, errors.New("protected peer or fixed audience mismatch")
		}
		if !binding.LocalProviderContext {
			scope[peer.Field], err = json.Marshal(peer.ID)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	if len(owners) > 0 {
		scope[binding.IdentityProjection.BotOwnersField], err = json.Marshal(owners)
		if err != nil {
			return nil, nil, err
		}
	}
	actorID, err := binding.IdentityProjection.Subjects[actor].MarshalJSON()
	if err != nil {
		return nil, nil, err
	}
	scope[binding.IdentityProjection.ActorField] = bytes.Clone(actorID)
	scope[binding.IdentityProjection.AudienceField], err = json.Marshal(readers)
	return scope, allowed, err
}

func validateProtectedContext(env conversation.Envelope, w config.Workflow) error {
	a, proof := env.AccessContext, env.AccessProof
	if a == nil || proof == nil || a.Subject.Namespace != w.Access.Namespace || a.ContextObservedAt.IsZero() || a.AllowedInputSubjects == nil {
		return errors.New("missing protected authority")
	}
	digest, err := w.Access.Digest()
	if err != nil {
		return err
	}
	binding := *w.Access
	if digest != proof.ProjectionDigest {
		// Only accept a retired static projection if the live directory can
		// reproduce its exact digest. Never trust a historical subject mapping.
		if !w.ParticipantRouting || !binding.VerifyAccountCards || !slices.Contains(w.HistoryNamespaces, w.ID) || len(binding.IdentityProjection.Subjects) != 0 {
			return errProjectionChanged
		}
		binding, err = resolveLiveHumans(context.Background(), binding, proof.AudienceSubjects)
		if err != nil {
			return err
		}
		if !matchesPriorProjection(binding, proof.AudienceSubjects, proof.ProjectionDigest) {
			return errProjectionChanged
		}
	}
	scope, allowed, err := projectAccess(binding, proof.AudienceSubjects, a.Subject.ID)
	if err != nil {
		return err
	}
	if len(allowed) != len(*a.AllowedInputSubjects) {
		return errors.New("protected input authority mismatch")
	}
	seen := make(map[api.AccessSubject]bool, len(allowed))
	for _, subject := range *a.AllowedInputSubjects {
		if seen[subject] || !slices.Contains(allowed, subject) {
			return errors.New("protected input authority mismatch")
		}
		seen[subject] = true
	}
	want, err := json.Marshal(scope)
	if err != nil {
		return err
	}
	actual, err := json.Marshal(a.ScopeContext)
	if err != nil || !bytes.Equal(want, actual) {
		return errors.New("protected service projection mismatch")
	}
	return nil
}

func protectedContract(s *conversation.Session, r *conversation.Run, w config.Workflow, key conversation.Key) (conversation.Envelope, error) {
	if s == nil || r == nil || w.Access == nil {
		return conversation.Envelope{}, errors.New("missing protected run")
	}
	env, err := contract(*s, *r)
	if err != nil {
		return env, err
	}
	a := env.AccessContext
	invocation := key.Invocation(env.Anchor)
	if env.Report != nil {
		card, readErr := loadReportCard()
		if readErr != nil || !env.Report.Valid(card) || !reportMethodInputBound(env, card) {
			return env, errors.New("unknown report admission")
		}
		invocation = env.Report.Invocation(invocation)
		if a == nil || a.Assignment == nil {
			return env, errReportBinding
		}
		signed, err := reportAssignment(env, card, key.Source)
		if err != nil {
			return env, err
		}
		if err = frozenAssignmentContext(env, w, signed); err != nil {
			return env, err
		}
		if signed.ReportJob != nil {
			// During before_run the input can still be pending delivery to the model.
			// The run itself has already been durably registered with this one input.
			count := 0
			for _, m := range s.Messages {
				if m.RunID != r.ID || m.Role != "user" {
					continue
				}
				if m.ExternalKey != key.MessageKey(env.Anchor) || m.Text != signed.Text || !conversation.HasMetadata(m.Metadata) {
					return env, errReportBinding
				}
				count++
			}
			if count != 1 {
				return env, errReportBinding
			}
		}
	} else if err = validateProtectedContext(env, w); err != nil {
		return env, err
	}
	if env.ContextStart == nil || env.ContextStart.CreatedAt <= 0 || !config.ValidID(env.ContextStart.PostID) || env.Key() != key || a.InvocationID != invocation {
		return env, errors.New("unknown protected context provenance")
	}
	return env, nil
}

// confirmAudience observes the channel, its membership and the active recipient types.
func (e *Engine) confirmAudience(ctx context.Context, w config.Workflow, key conversation.Key) ([]string, time.Time, error) {
	return e.readAudience(ctx, w, key, nil)
}

func (e *Engine) confirmInputAudience(ctx context.Context, w config.Workflow, key conversation.Key, anchor string) ([]string, time.Time, error) {
	if reviewedQuestion(key, anchor) {
		ctx = transition.Read{Context: ctx, Channel: key.Channel, Root: key.Root}
	}
	return e.confirmAudience(ctx, w, key)
}

type acceptedRosterKey struct{}

// Compare only a complete successful observation with the signed roster.
// A malformed response is not evidence that a reader joined or left.
func audienceChanged(accepted, observed []string) bool {
	if len(accepted) == 0 || len(observed) == 0 {
		return false
	}
	current := slices.Clone(observed)
	slices.Sort(current)
	for i, id := range current {
		if !config.ValidID(id) || i > 0 && current[i-1] == id {
			return false
		}
	}
	frozen := slices.Clone(accepted)
	slices.Sort(frozen)
	return !slices.Equal(frozen, current)
}

// readAudience optionally retains public usernames from the same verified membership scan.
func (e *Engine) readAudience(ctx context.Context, w config.Workflow, key conversation.Key, usernames map[string]string) ([]string, time.Time, error) {
	if w.OrdinaryUse() {
		o, err := e.observeOrdinary(ctx, w, key)
		if err != nil {
			return nil, time.Time{}, err
		}
		return o.ids(), time.Unix(o.ObservedAt, 0).UTC(), nil
	}
	observed := time.Now().UTC()
	ch, err := e.MM.Channel(ctx, key.Channel)
	if err != nil {
		traceFrom(ctx).log("route", "failed", "channel_read_failed")
		return nil, time.Time{}, err
	}

	if !ch.ActiveLocal(key.Channel) || !protectedChannelType(w, ch.Type) || w.Access.BotID != e.Bot.ID || !slices.Contains(w.IncludeIDs, key.Channel) {
		reason := "channel_binding_mismatch"
		switch ch.Shared {
		case mattermost.SharedChannel:
			reason = "shared_channel"
		case "":
			reason = "sharing_unknown"
		}
		traceFrom(ctx).log("route", "failed", reason)
		return nil, time.Time{}, errors.New("protected channel binding mismatch")
	}
	var audience []string
	if w.AgentID != "" && ch.Type == "O" {
		source, ok := e.MM.(interface {
			TeamAudience(context.Context, string) ([]string, string, error)
		})
		if !ok {
			return nil, time.Time{}, errors.New("team audience API unavailable")
		}
		audience, _, err = source.TeamAudience(ctx, ch.TeamID)
	} else {
		audience, err = e.MM.Audience(ctx, key.Channel)
	}
	if err != nil {
		traceFrom(ctx).log("route", "failed", "roster_unavailable")
		return nil, time.Time{}, err
	}
	accepted, checkingOutput := ctx.Value(acceptedRosterKey{}).([]string)
	if checkingOutput && audienceChanged(accepted, audience) {
		return nil, time.Time{}, errObservedDenial
	}
	if w.ParticipantRouting && ch.Type == "D" && len(audience) != 2 {
		traceFrom(ctx).log("route", "failed", "direct_roster_mismatch")
		return nil, time.Time{}, errors.New("unconfirmed participant channel")
	}
	if len(audience) == 0 || !slices.Contains(audience, e.Bot.ID) {
		traceFrom(ctx).log("route", "failed", "bot_missing")
		return nil, time.Time{}, errors.New("bot missing from audience")
	}
	// Missing status must not silently admit a participant thread. Only the
	// reviewed pair can request independent routing on this new failure.
	memberCtx := ctx
	_, reviewed := ctx.(transition.Read)
	if !reviewed && w.AgentID == "counsel" && w.ID == agentcontract.CounselWorkflow && key.Root != "" && (ch.Type == "P" || ch.Type == "G") {
		memberCtx = transition.Read{Context: ctx, Channel: key.Channel, Root: key.Root}
	}
	// Confirm every recipient other than the authenticated execution bot.
	for _, id := range audience {
		if id == e.Bot.ID {
			continue
		}
		user, err := e.MM.User(memberCtx, id)
		if err != nil {
			traceFrom(ctx).log("route", "failed", "member_read_failed")
			if reviewed && errors.Is(err, mattermost.ErrMemberStatus) {
				return nil, time.Time{}, errReaderMismatch
			}
			return nil, time.Time{}, err
		}
		expectBot := w.Access.ReceiveOnly(id)
		if user.ID != id || user.DeleteAt != 0 || user.IsBot != expectBot {
			traceFrom(ctx).memberUnconfirmed(user.ID != id, user.DeleteAt != 0, expectBot)
			if checkingOutput && user.ID == id {
				return nil, time.Time{}, errors.Join(errReaderMismatch, errObservedDenial)
			}
			return nil, time.Time{}, errReaderMismatch
		}
		if _, wanted := usernames[id]; wanted && !user.IsBot {
			usernames[id] = user.Username
		}
	}
	if time.Since(observed) >= time.Minute {
		traceFrom(ctx).log("route", "failed", "roster_expired")
		return nil, time.Time{}, errors.New("audience observation expired")
	}
	if err := confirmAccountCards(ctx, w.Access, audience); err != nil {
		return nil, time.Time{}, err
	}
	if err := confirmBotRecipients(ctx, w.Access, audience); err != nil {
		return nil, time.Time{}, err
	}
	if time.Since(observed) >= time.Minute {
		traceFrom(ctx).log("route", "failed", "roster_expired")
		return nil, time.Time{}, errors.New("audience observation expired")
	}
	return audience, observed, nil
}

// Admission is called after the coordinator reserves a run slot. The result is
// frozen in the existing pending input, then in the core's accepted metadata.
func (e *Engine) admission(ctx context.Context, w config.Workflow, key conversation.Key, env conversation.Envelope, posts []mattermost.Post) (*api.AccessContext, *conversation.AccessProof, error) {
	audience, observed, err := e.confirmInputAudience(ctx, w, key, env.Anchor)
	if err != nil {
		return nil, nil, err
	}
	var subject string
	for _, post := range posts {
		if !slices.Contains(env.TriggerIDs, post.ID) {
			if len(w.DeferredRoots) > 0 && post.ID == key.Root && slices.Contains(env.ContextIDs, post.ID) &&
				(!slices.Contains(audience, post.UserID) || w.Access.ReceiveOnly(post.UserID)) {
				return nil, nil, errors.New("deferred author outside audience")
			}
			continue
		}
		if !slices.Contains(audience, post.UserID) || w.Access.ReceiveOnly(post.UserID) {
			return nil, nil, errors.New("trigger author outside audience")
		}
		if post.ID == env.Anchor {
			subject = post.UserID
		}
	}
	scope, allowed, err := projectAccess(*w.Access, audience, subject)
	if err != nil {
		return nil, nil, err
	}
	digest, err := w.Access.Digest()
	if err != nil {
		return nil, nil, err
	}
	var descriptor *agentcontract.Audience
	if w.AgentID != "" {
		value, err := e.describeAudience(ctx, w, key, audience)
		if err != nil {
			return nil, nil, err
		}
		descriptor = &value
	}
	proof := &conversation.AccessProof{Audience: descriptor, AudienceSubjects: slices.Clone(audience), ProjectionDigest: digest}
	access := &api.AccessContext{InvocationID: key.Invocation(env.Anchor), Subject: api.AccessSubject{Namespace: w.Access.Namespace, ID: subject}, ScopeContext: scope, ContextObservedAt: observed, AllowedInputSubjects: &allowed}
	return access, proof, nil
}

func (e *Engine) cleanPending(ctx context.Context, p pending) (pending, error) {
	// Only frozen trigger posts enter this builder. Do not transfer an old payload,
	// a previous file index, or context from the previous sandbox.
	builder := conversation.Builder{Source: e.MM, Config: e.Config, Workflow: p.Workflow, Bot: e.Bot}
	builder.WaitingMentions = p.Envelope.WaitingMentions
	builder.ResumeBoundary = p.Envelope.ContextStart
	env, messages, err := builder.RebuildTriggers(ctx, p.Envelope.Key(), p.Channel, p.TriggerPosts, p.Envelope.TriggerIDs, time.Now())
	if err != nil {
		return p, err
	}
	if env.Anchor != p.Envelope.Anchor || !slices.Equal(env.TriggerIDs, p.Envelope.TriggerIDs) {
		return p, errors.New("clean input changed its frozen triggers")
	}
	env.AccessContext = p.Envelope.AccessContext
	env.AccessProof = p.Envelope.AccessProof
	p.Envelope, p.Messages, p.Session = env, messages, ""
	return p, nil
}

func (e *Engine) describeAudience(ctx context.Context, w config.Workflow, key conversation.Key, readers []string) (agentcontract.Audience, error) {
	ch, err := e.MM.Channel(ctx, key.Channel)
	a := agentcontract.Audience{Kind: "exact", Instance: w.Mattermost.BaseURL, ChannelID: key.Channel, ChannelType: ch.Type, Complete: true}
	if err != nil || !ch.ActiveLocal(key.Channel) {
		return a, errors.New("channel audience unavailable")
	}
	if ch.Type == "O" {
		if !w.PublicTeamAudience {
			return a, errors.New("unconfirmed public audience")
		}
		source, ok := e.MM.(interface {
			TeamAudience(context.Context, string) ([]string, string, error)
		})
		if !ok {
			return a, errors.New("team API unavailable")
		}
		current, revision, err := source.TeamAudience(ctx, ch.TeamID)
		if err != nil || !slices.Equal(current, readers) {
			return a, errors.New("team changed during observation")
		}
		a.Kind = "team-current"
		a.Groups = []agentcontract.AudienceGroup{{Instance: w.Mattermost.BaseURL, TeamID: ch.TeamID, Revision: revision}}
	}
	return a, a.Validate()
}

func protectedChannelType(w config.Workflow, kind string) bool {
	if w.OrdinaryUse() || w.ParticipantRouting {
		return kind == "P" && w.PrivateChannels || kind == "D" && w.DirectMessages || kind == "G" && w.GroupMessages || kind == "O" && w.PublicTeamAudience
	}
	return kind == "P" || w.AgentID != "" && (kind == "D" || kind == "O" && w.PublicTeamAudience)
}
