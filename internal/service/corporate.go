package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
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
	denied := errors.New("audience unconfirmed")
	if a.Delivery.Connector != "mattermost" || a.Delivery.Source != e.SourceID {
		return denied
	}
	e.corporateMu.RLock()
	cfg := e.Config
	if e.corporateConfig != nil {
		cfg = *e.corporateConfig
	}
	w, err := cfg.Route(a.Delivery.Chat, a.Audience.ChannelType)
	e.corporateMu.RUnlock()
	if err != nil || w == nil || w.Draining || w.AgentID != a.Agent || w.Access == nil || !w.Access.VerifyAccountCards {
		return denied
	}
	key := conversation.Key{Source: e.SourceID, Workflow: w.ID, Channel: a.Delivery.Chat, Root: a.Delivery.Thread}
	roster, _, err := e.confirmAudience(ctx, *w, key)
	if err != nil {
		return errors.Join(denied, err)
	}
	if audienceRevision(*w, roster) != a.Confirmation.Revision {
		return denied
	}
	readers, err := corporateReaders(*w, roster)
	if err != nil {
		return denied
	}
	copy := a
	copy.Readers = readers
	descriptor, err := e.describeAudience(ctx, *w, key, roster)
	if err != nil {
		return errors.Join(denied, err)
	}
	copy.Audience = descriptor
	if copy.Digest() != a.Digest() {
		return denied
	}
	return nil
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
	// A smaller private audience must consist solely of the same verified
	// identities. Preserve the signed readers for the digest comparison, so
	// the channel, policy, service recipient and assignment still have to match.
	if serviceRecipient && w.ParticipantRouting && ch.Type == "P" && a.Audience.ChannelType == "P" &&
		len(copy.Readers) > 0 && len(copy.Readers) < len(a.Readers) {
		for _, reader := range copy.Readers {
			if !slices.Contains(a.Readers, reader) {
				return errWithholdOutput
			}
		}
		copy.Readers = a.Readers
	}
	now := publicBotOutputNow()
	if err != nil || observed.IsZero() || observed.After(now) || now.Sub(observed) >= time.Minute || a.Confirmation.ObservedAt.After(now) || copy.Digest() != a.Digest() {
		return errWithholdOutput
	}
	return nil
}

// confirmExternal serves Core. A scheduled assignment is valid only while its
// approved occurrence is registered and current.
func (e *Engine) confirmExternal(ctx context.Context, a agentcontract.Assignment) error {
	if !currentSchedule(a, e.SourceID, time.Now()) {
		return errScheduleUnconfirmed
	}
	return e.confirmCorporate(scheduleTrace(ctx, a.Delivery.Thread, a.Delivery.Message), a)
}

func (e *Engine) setCorporateConfig(cfg config.Config) {
	e.corporateMu.Lock()
	defer e.corporateMu.Unlock()
	e.corporateConfig = &cfg
}
