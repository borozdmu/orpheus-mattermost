package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

var publicBotOutputNow = time.Now

func corporateReaders(w config.Workflow, roster []string) ([]agentcontract.Principal, error) {
	var readers []agentcontract.Principal
	if w.Access == nil {
		return nil, errors.New("corporate audience missing")
	}
	resolved, err := resolveLiveHumans(context.Background(), *w.Access, roster)
	if err != nil {
		return nil, err
	}
	w.Access = &resolved
	if err := w.Access.Validate(); err != nil {
		return nil, err
	}
	for _, id := range roster {
		if id == w.Access.BotID || w.Access.IsServiceRecipient(id) {
			continue
		}
		mapped, ok := w.Access.IdentityProjection.Subjects[id]
		botID := ""
		if bot := w.Access.RegisteredBot(id); bot != nil {
			mapped, ok = bot.OwnerUserID, true
			rawBot, err := bot.BotID.MarshalJSON()
			if err != nil {
				return nil, err
			}
			botID = strings.Trim(string(rawBot), "\"")
		}
		if peer := w.Access.Peer; peer != nil && peer.ID == id && len(peer.BotID) > 0 && len(peer.OwnerUserID) > 0 {
			mapped, ok = peer.OwnerUserID, true
			rawBot, err := peer.BotID.MarshalJSON()
			if err != nil {
				return nil, err
			}
			botID = strings.Trim(string(rawBot), "\"")
		}
		if !ok {
			return nil, errors.New("unmapped reader")
		}
		raw, err := mapped.MarshalJSON()
		if err != nil {
			return nil, err
		}
		readers = append(readers, agentcontract.Principal{BotID: botID, Namespace: w.Access.Namespace, ID: id, PrincipalID: strings.Trim(string(raw), "\"")})
	}
	return readers, nil
}

// Both execution bots are outside the employee directory. Bind the
// optional service recipient to the signed assignment so its arrival or
// departure invalidates confirmation even when every human stays.
func audienceRevision(w config.Workflow, roster []string) string {
	if w.Access != nil && w.Access.ServiceRecipient != "" && slices.Contains(roster, w.Access.ServiceRecipient) {
		return w.EffectiveRevision + ":service:" + w.Access.ServiceRecipient
	}
	return w.EffectiveRevision
}

func corporateAssignment(p *pending) error {
	return signCorporateAssignment(p, nil)
}

// The provider binds one invocation to one immutable assignment. Compare
// the fresh decision at the original observation time, without changing
// either signed request or extending the lifetime of the original proof.
func sameSubmission(previous, clean pending) bool {
	old, current := previous.Envelope.AccessContext, clean.Envelope.AccessContext
	if old == nil || current == nil || old.Assignment == nil || current.Assignment == nil ||
		old.InvocationID != current.InvocationID || old.Subject != current.Subject ||
		!reflect.DeepEqual(old.AllowedInputSubjects, current.AllowedInputSubjects) ||
		!reflect.DeepEqual(old.ScopeContext, current.ScopeContext) ||
		!reflect.DeepEqual(previous.Envelope.AccessProof, clean.Envelope.AccessProof) {
		return false
	}
	issued, err := agentcontract.Decode(*old.Assignment)
	if err != nil || issued.ReportJob != nil || !issued.Confirmation.ObservedAt.Equal(old.ContextObservedAt) {
		return false
	}
	candidate, err := agentcontract.Decode(*current.Assignment)
	if err != nil {
		return false
	}
	candidate.Confirmation.ObservedAt = issued.Confirmation.ObservedAt
	return candidate.Digest() == issued.Confirmation.Digest
}

// An accepted predecessor supplies the already authorised identity and scope.
// A missing report grant on a legacy predecessor requires one ordinary admission.
func signCorporateAssignment(p *pending, predecessor *agentcontract.Assignment) error {
	w := p.Workflow
	if w.AgentID == "" {
		return nil
	}
	a, proof := p.Envelope.AccessContext, p.Envelope.AccessProof
	if a == nil || proof == nil || proof.Audience == nil || !w.Access.VerifyAccountCards {
		return errors.New("corporate agent requires confirmed employee cards")
	}
	var readers []agentcontract.Principal
	var author agentcontract.Principal
	var err error
	if predecessor != nil && predecessor.ReportJob != nil {
		readers, author = predecessor.Readers, predecessor.Author
	} else {
		readers, err = corporateReaders(w, proof.AudienceSubjects)
		if err != nil {
			return err
		}
		for _, r := range readers {
			if r.ID == a.Subject.ID {
				author = r
			}
		}
	}
	var text []string
	for _, m := range p.Messages {
		text = append(text, m.Text)
	}
	task := agentcontract.Assignment{Audience: *proof.Audience, ProviderContext: a.ScopeContext, Schema: agentcontract.Version, InvocationID: a.InvocationID, Agent: w.AgentID, Author: author, Readers: readers, Text: strings.Join(text, "\n\n"), Delivery: agentcontract.Route{Connector: "mattermost", Source: p.Envelope.Source, Chat: p.Envelope.Channel, Thread: p.Envelope.Root, Message: p.Envelope.Anchor}, Confirmation: agentcontract.Confirmation{Revision: audienceRevision(w, proof.AudienceSubjects), ObservedAt: a.ContextObservedAt}}
	if w.ParticipantRouting && p.Envelope.Report == nil {
		if task.Audience.ChannelType == "P" {
			task.MattermostTeamID = p.Channel.TeamID
		}
		task.ContinuousRun = true
		if !task.RetainsPermissions() {
			task.ContinuousRun = false
			task.DeliveryJournal = true
		}
	}
	if stage := p.Envelope.Report; stage != nil {
		card, err := loadReportCard()
		if err != nil {
			return err
		}
		binding, err := p.Envelope.ReportBinding(card)
		if err != nil {
			return err
		}
		if len(p.Messages) != 1 {
			return errReportBinding
		}
		job, err := uuid.Parse(stage.Job)
		if err != nil {
			return errReportBinding
		}
		task.ReportJob = &agentcontract.ReportJob{JobID: job, BindingSHA256: binding, InputSHA256: agentcontract.ReportInputSHA256(p.Messages[0].Text)}
		switch {
		case predecessor != nil && predecessor.ReportJob != nil:
			old := predecessor.ReportJob
			if old.JobID != task.ReportJob.JobID || old.BindingSHA256 != binding || predecessor.InvocationID == a.InvocationID {
				return errReportBinding
			}
			task.ReportJob.PreviousInvocationID = new(predecessor.InvocationID)
		case predecessor == nil && (stage.Number != 1 || stage.Attempt != 0):
			return errReportBinding
		}
	}
	for _, f := range p.Envelope.Request.Files {
		task.Attachments = append(task.Attachments, agentcontract.Attachment{ID: f.FileID, Name: f.Name})
	}
	if err = task.Seal(os.Getenv("ORPHEUS_AUDIENCE_SECRET")); err != nil {
		return err
	}
	raw, err := json.Marshal(task)
	if err != nil {
		return err
	}
	a.Assignment = new(json.RawMessage(raw))
	return nil
}
func (e *Engine) confirmCorporate(ctx context.Context, a agentcontract.Assignment) error {
	return e.confirmForThread(ctx, a, nil)
}
func (e *Engine) confirmForThread(ctx context.Context, a agentcontract.Assignment, occurrence *registeredOccurrence) error {
	denied := errors.New("audience unconfirmed")
	if a.Delivery.Connector != "mattermost" || a.Delivery.Source != e.SourceID {
		return denied
	}
	w, err := e.corporateRoute(a.Delivery.Chat, a.Audience.ChannelType)
	if err != nil || w == nil || w.Draining || w.AgentID != a.Agent || w.Access == nil || !w.Access.VerifyAccountCards {
		return denied
	}
	key := conversation.Key{Source: e.SourceID, Workflow: w.ID, Channel: a.Delivery.Chat, Root: a.Delivery.Thread}
	roster, _, err := e.confirmInputAudience(ctx, *w, key, a.Delivery.Message)
	if err != nil {
		return errors.Join(denied, err)
	}
	revision := audienceRevision(*w, roster)
	current := a
	if occurrence != nil && occurrence.participants() {
		if !w.ParticipantRouting || !slices.Contains(w.Services, "kord") || !occurrence.matches(a, time.Now()) ||
			w.Mattermost.Source(e.Bot.ID) != e.SourceID || !e.scheduleRoot(ctx, a.Delivery.Chat, occurrence.RootID) {
			return denied
		}
		resolved, err := resolveLiveHumans(ctx, *w.Access, roster)
		if err != nil {
			return denied
		}
		w.Access = &resolved
		current.ProviderContext, _, err = projectAccess(resolved, roster, a.Author.ID)
		if err != nil {
			return denied
		}
		revision += occurrence.launchSuffix()
	}
	if revision != a.Confirmation.Revision {
		return denied
	}
	readers, err := corporateReaders(*w, roster)
	if err != nil {
		return errors.Join(denied, err)
	}
	current.Readers = readers
	descriptor, err := e.describeAudience(ctx, *w, key, roster)
	if err != nil {
		return errors.Join(denied, err)
	}
	if a.MattermostTeamID != "" {
		ch, err := e.MM.Channel(ctx, key.Channel)
		if err != nil || !ch.ActiveLocal(key.Channel) || ch.Type != "P" || ch.TeamID != a.MattermostTeamID {
			return denied
		}
	}
	current.Audience = descriptor
	if current.Digest() != a.Digest() {
		return errors.Join(denied, errObservedDenial)
	}
	return nil
}

func recheckParticipantOutput(w config.Workflow, key conversation.Key, anchor string) bool {
	if reviewedQuestion(key, anchor) {
		return true
	}
	if w.AgentID != "counsel" || w.Access == nil {
		return false
	}
	// Use the configured recipient, even when Beta was absent at admission.
	// The full signed roster must catch joins as well as departures.
	return len(w.Access.BotRecipients) > 0 ||
		w.ID == agentcontract.CounselWorkflow && w.Access.ServiceRecipient != ""
}

// Only the signed opt-in authorizes the new journal. A receipt never
// replaces a current audience check or extends the assignment lifetime.
func (e *Engine) participantOutput(ctx context.Context, w config.Workflow, key conversation.Key, env conversation.Envelope) error {
	return e.checkParticipantOutput(ctx, w, key, env, nil)
}

// Decision cards retain their own policy. Ordinary participant answers must
// match the signed audience before each upload and each part of the reply.
func participantAnswer(a agentcontract.Assignment) bool {
	return a.ContinuousRun && a.MattermostReply == nil && a.ScheduledText == nil && a.ReportJob == nil
}

func (e *Engine) checkParticipantOutput(ctx context.Context, w config.Workflow, key conversation.Key, env conversation.Envelope, refusal *outputRefusal) error {
	a, err := e.signedThreadInput(w, key, env)
	if err != nil || !a.UsesDeliveryJournal() {
		return delivery.ErrBinding
	}
	if a.ContinuousRun {
		if err := e.checkReplyChannel(ctx, key, a); err != nil {
			return err
		}
		if refusal != nil {
			if !w.ParticipantRouting || !participantAnswer(a) {
				return delivery.ErrBinding
			}
			if _, held := e.pendingOutputRefusals.Load(refusal.key); held {
				return delivery.ErrAudienceRevoked
			}
			seen, err := e.MM.AccessRefusals(ctx, e.Bot.ID, key.External())
			if err != nil {
				return err
			}
			if seen[refusal.key] {
				refusal.saved = true
				return delivery.ErrAudienceRevoked
			}
		}
		// Decision cards (no answer receipt) retain their previous policy.
		if refusal != nil || a.Agent == "finance" || recheckParticipantOutput(w, key, env.Anchor) {
			protected := refusal != nil || a.Agent == "counsel" || a.Agent == "finance"
			if protected {
				ctx = context.WithValue(ctx, acceptedRosterKey{}, env.AccessProof.AudienceSubjects)
			}
			err := e.confirmCorporate(ctx, a)
			if protected && errors.Is(err, errObservedDenial) {
				return delivery.ErrAudienceRevoked
			}
			return err
		}
		return nil
	}
	if a.Verify(os.Getenv("ORPHEUS_AUDIENCE_SECRET"), time.Now()) != nil || validateProtectedContext(env, w) != nil {
		return errWithholdOutput
	}
	if err := e.confirmCorporate(ctx, a); err != nil {
		return errWithholdOutput
	}
	return nil
}

func (e *Engine) checkReplyChannel(ctx context.Context, key conversation.Key, a agentcontract.Assignment) error {
	ch, err := e.MM.Channel(ctx, key.Channel)
	if err != nil {
		return err
	}
	if !ch.ActiveLocal(key.Channel) || ch.Type != a.Audience.ChannelType ||
		(a.MattermostTeamID != "" && a.MattermostTeamID != ch.TeamID) ||
		(ch.Type == "O" && (len(a.Audience.Groups) != 1 || ch.TeamID != a.Audience.Groups[0].TeamID)) {
		return delivery.ErrBinding
	}
	return nil
}

// A schedule registration and a publication use the same signed input.
// Registration only proves the existing thread, without reading the chat.
func (e *Engine) participantAssignment(w config.Workflow, key conversation.Key, env conversation.Envelope) (agentcontract.Assignment, error) {
	a, err := e.signedThreadInput(w, key, env)
	if err != nil || !a.ContinuousRun {
		return agentcontract.Assignment{}, delivery.ErrBinding
	}
	return a, nil
}

// Verify historical identity only. This does not grant retention or publication.
func (e *Engine) signedThreadInput(w config.Workflow, key conversation.Key, env conversation.Envelope) (agentcontract.Assignment, error) {
	access, proof := env.AccessContext, env.AccessProof
	if access == nil || access.Assignment == nil || proof == nil || env.Report != nil ||
		env.Key() != key || env.Workflow != w.ID || env.Source != e.SourceID ||
		w.Access == nil || w.Access.BotID != e.Bot.ID || w.Mattermost.Source(e.Bot.ID) != e.SourceID ||
		access.InvocationID != key.Invocation(env.Anchor) || env.Revision == "" {
		return agentcontract.Assignment{}, delivery.ErrBinding
	}
	a, err := agentcontract.Decode(*access.Assignment)
	bound := w
	bound.EffectiveRevision = env.Revision
	if err != nil || a.ReportJob != nil || a.Confirmation.ObservedAt.After(time.Now()) ||
		a.Verify(os.Getenv("ORPHEUS_AUDIENCE_SECRET"), a.Confirmation.ObservedAt) != nil ||
		!a.Confirmation.ObservedAt.Equal(access.ContextObservedAt) || a.InvocationID != access.InvocationID ||
		a.Confirmation.Revision != audienceRevision(bound, proof.AudienceSubjects) ||
		a.Author.Namespace != access.Subject.Namespace || a.Audience.ChannelID != key.Channel ||
		a.Delivery != (agentcontract.Route{Connector: "mattermost", Source: key.Source, Chat: key.Channel, Thread: key.Root, Message: env.Anchor}) ||
		frozenAssignmentContext(env, w, a) != nil {
		return agentcontract.Assignment{}, delivery.ErrBinding
	}
	return a, nil
}

// confirmBotOutput authenticates the historical assignment and compares it
// with this publication's fresh roster, policy and final audience observation.
func (e *Engine) confirmBotOutput(ctx context.Context, env conversation.Envelope, key conversation.Key, roster []string, observed time.Time, serviceRecipient bool) error {
	ch, err := e.MM.Channel(ctx, key.Channel)
	if err != nil {
		return err
	}
	if !ch.ActiveLocal(key.Channel) {
		return errWithholdOutput
	}
	if ch.Type != "O" && env.AccessProof.Audience != nil && env.AccessProof.Audience.ChannelType != "O" && !serviceRecipient {
		return nil
	}
	if env.AccessContext.Assignment == nil {
		return errWithholdOutput
	}
	a, err := agentcontract.Decode(*env.AccessContext.Assignment)
	if err != nil || a.Verify(os.Getenv("ORPHEUS_AUDIENCE_SECRET"), a.Confirmation.ObservedAt) != nil ||
		!a.Confirmation.ObservedAt.Equal(env.AccessContext.ContextObservedAt) ||
		a.Author.ID != env.AccessContext.Subject.ID || a.Author.Namespace != env.AccessContext.Subject.Namespace ||
		a.InvocationID != env.AccessContext.InvocationID || a.Delivery.Source != env.Source ||
		a.Delivery.Source != e.SourceID || a.Delivery.Connector != "mattermost" ||
		a.Delivery.Chat != env.Channel || a.Delivery.Thread != env.Root || a.Delivery.Message != env.Anchor {
		return errWithholdOutput
	}
	e.corporateMu.RLock()
	cfg := e.Config
	if e.corporateConfig != nil {
		cfg = *e.corporateConfig
	}
	w, err := cfg.Route(key.Channel, a.Audience.ChannelType)
	e.corporateMu.RUnlock()
	if err != nil || w == nil || w.Draining || w.Access == nil || !w.Access.VerifyAccountCards || validateProtectedContext(env, *w) != nil {
		return errWithholdOutput
	}
	copy := a
	copy.Agent, copy.Confirmation.Revision = w.AgentID, audienceRevision(*w, roster)
	copy.ProviderContext = env.AccessContext.ScopeContext
	copy.Readers, err = corporateReaders(*w, roster)
	if err != nil {
		return errWithholdOutput
	}
	copy.Audience, err = e.describeAudience(ctx, *w, key, roster)
	now := publicBotOutputNow()
	if err != nil || observed.IsZero() || observed.After(now) || now.Sub(observed) >= time.Minute || a.Confirmation.ObservedAt.After(now) || copy.Digest() != a.Digest() {
		return errWithholdOutput
	}
	return nil
}

// confirmExternal serves Core. A scheduled assignment is valid only while its
// approved occurrence is registered and current.
func (e *Engine) confirmExternal(ctx context.Context, a agentcontract.Assignment) error {
	if r := a.MattermostReply; r != nil {
		out, err := e.storedReply(ctx, a)
		if e.Replies == nil || err != nil || a.Delivery.Source != e.SourceID {
			return delivery.ErrBinding
		}
		ch, err := e.MM.Channel(ctx, r.OriginChat)
		if err != nil || !ch.ActiveLocal(r.OriginChat) {
			return delivery.ErrBinding
		}
		w, err := e.corporateRoute(r.OriginChat, ch.Type)
		if err != nil || w.ID != agentcontract.CounselWorkflow {
			return delivery.ErrBinding
		}
		return e.verifyReader(ctx, *w, conversation.Key{Workflow: w.ID, Source: e.SourceID, Channel: r.OriginChat, Root: r.OriginThread}, a, out)
	}
	ctx = scheduleTrace(ctx, a.Delivery.Thread, a.Delivery.Message)
	if a.ScheduledText == nil {
		if !currentSchedule(a, e.SourceID, time.Now()) {
			return errScheduleUnconfirmed
		}
		return e.confirmCorporate(ctx, a)
	}
	sid, err := uuid.Parse(a.ScheduledText.ScheduleID)
	if err != nil {
		return errScheduleUnconfirmed
	}
	p, err := readOccurrence(scheduleRegistryDir, sid, a.InvocationID)
	if err != nil || !p.participants() || !p.matches(a, time.Now()) ||
		e.confirmForThread(ctx, a, &p) != nil || !p.stillPublished(scheduleRegistryDir) {
		return errScheduleUnconfirmed
	}
	return nil
}

func (e *Engine) setCorporateConfig(cfg config.Config) {
	e.corporateMu.Lock()
	defer e.corporateMu.Unlock()
	e.corporateConfig = &cfg
}
