package service

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

// The signed original scope and recipients are part of the accepted job. Check
// the stored projection without asking the identity directory to issue it again.
func frozenReportContext(env conversation.Envelope, w config.Workflow, a agentcontract.Assignment) error {
	proof, access := env.AccessProof, env.AccessContext
	if w.Access == nil || proof == nil || proof.Audience == nil || access == nil || access.AllowedInputSubjects == nil ||
		a.Agent != w.AgentID || a.Author.BotID != "" || a.Author.Namespace != w.Access.Namespace || a.Author.ID != access.Subject.ID ||
		env.Request.BotID != w.Access.BotID || a.Audience.Instance != w.Mattermost.BaseURL || !w.Access.VerifyAccountCards ||
		attachments.ObjectHash(a.ProviderContext) != attachments.ObjectHash(access.ScopeContext) ||
		attachments.ObjectHash(a.Audience) != attachments.ObjectHash(proof.Audience) {
		return errReportBinding
	}
	digest, err := w.Access.Digest()
	if err != nil || digest != proof.ProjectionDigest {
		return errReportBinding
	}
	roster := []string{w.Access.BotID}
	allowed := map[api.AccessSubject]bool{{ID: w.Access.BotID, Namespace: w.Access.Namespace}: true}
	for _, r := range a.Readers {
		if r.ID == w.Access.BotID || !config.ValidID(r.ID) || r.Namespace != w.Access.Namespace || w.Access.ReceiveOnly(r.ID) != (r.BotID != "") {
			return errReportBinding
		}
		roster = append(roster, r.ID)
		if r.BotID == "" {
			allowed[api.AccessSubject{ID: r.ID, Namespace: r.Namespace}] = true
		}
	}
	slices.Sort(roster)
	members := slices.Clone(proof.AudienceSubjects)
	slices.Sort(members)
	if !slices.Equal(roster, members) {
		return errReportBinding
	}
	for _, input := range *access.AllowedInputSubjects {
		if !allowed[input] {
			return errReportBinding
		}
		delete(allowed, input)
	}
	if len(allowed) != 0 {
		return errReportBinding
	}
	return nil
}

// Keep the native receiver, protected channel and route fixed even during
// internal material reads. External transfers also confirm the current readers.
func (e *Engine) reportRoute(ctx context.Context, env conversation.Envelope, a agentcontract.Assignment) error {
	if a.Delivery.Source != e.SourceID || a.Delivery.Source != env.Source || a.Delivery.Chat != env.Channel || a.Delivery.Thread != env.Root || a.Delivery.Message != env.Anchor {
		return errReportBinding
	}
	w, err := e.corporateRoute(env.Channel, a.Audience.ChannelType)
	if err != nil || w.Access == nil || w.Draining || w.ID != env.Workflow || w.AgentID != a.Agent || w.EffectiveRevision != a.Confirmation.Revision || e.Bot.ID != w.Access.BotID || w.Mattermost.Source(e.Bot.ID) != env.Source || w.Mattermost.BaseURL != a.Audience.Instance {
		return errReportBinding
	}
	ch, err := e.MM.Channel(ctx, env.Channel)
	if err != nil {
		return err
	}
	if ch.ID != env.Channel || ch.Type != a.Audience.ChannelType || !protectedChannelType(*w, ch.Type) || ch.DeleteAt != 0 || ch.Shared != nil && *ch.Shared {
		return errReportBinding
	}
	return nil
}

func reportAuthorityJournal(card reportjob.Card, stage *reportjob.Stage) (*reportjob.Publication, error) {
	j, err := openPublication(card)
	if err != nil {
		return nil, err
	}
	if stage == nil || stage.Storage != j.Approval.Registration() {
		_ = j.File.Close()
		return nil, errReportBinding
	}
	return j, nil
}

func checkReportWriter(ctx context.Context, card reportjob.Card, stage *reportjob.Stage, a agentcontract.Assignment) error {
	j, err := reportAuthorityJournal(card, stage)
	if err != nil {
		return err
	}
	defer func() { _ = j.File.Close() }()
	return j.CheckAuthorityStage(ctx, stage.Number, a.InvocationID.String())
}

func (e *Engine) closeReport(ctx context.Context, card reportjob.Card, stage *reportjob.Stage, a agentcontract.Assignment, outcome, run string) error {
	if a.ReportJob == nil {
		return nil
	}
	j, err := reportAuthorityJournal(card, stage)
	if err != nil {
		return err
	}
	defer func() { _ = j.File.Close() }()
	var previous string
	if p := a.ReportJob.PreviousInvocationID; p != nil {
		previous = p.String()
	}
	event, err := j.CloseAuthority(ctx, reportjob.PublicationEvent{Stage: stage.Number, Run: run, Invocation: a.InvocationID.String(), Action: "job-" + outcome, Digest: a.ReportJob.BindingSHA256, Former: previous, Connector: a.Delivery.Connector, Source: a.Delivery.Source})
	if err != nil {
		return err
	}
	return e.sendReportClose(ctx, card, event)
}

func (e *Engine) sendReportClose(ctx context.Context, card reportjob.Card, event reportjob.PublicationEvent) error {
	inv, err := uuid.Parse(event.Invocation)
	if err != nil {
		return err
	}
	job, err := uuid.Parse(card.Job)
	if err != nil {
		return err
	}
	outcome := strings.TrimPrefix(event.Action, "job-")
	closeID := uuid.NewSHA1(inv, []byte("mattermost.report-close.v1:"+outcome+":"+event.Run))
	// A lost response is retried with the same attestation even after restart.
	// Cache only a positive acknowledgement for this receiver's current job.
	e.mu.Lock()
	done := e.closedReport == closeID
	e.mu.Unlock()
	if done {
		return nil
	}
	check, ok := e.API.(interface {
		CloseReportJob(context.Context, agentcontract.ReportJobClose) error
	})
	if !ok {
		return errors.New("report closure unavailable")
	}
	req := agentcontract.ReportJobClose{RequestID: closeID, InvocationID: inv, JobID: job, BindingSHA256: event.Digest, Outcome: outcome, Connector: event.Connector, Source: event.Source}
	if event.Former != "" {
		previous, err := uuid.Parse(event.Former)
		if err != nil {
			return err
		}
		req.PreviousInvocationID = &previous
	}
	if err := req.Seal(os.Getenv("ORPHEUS_AUDIENCE_SECRET")); err != nil {
		return err
	}
	if err := check.CloseReportJob(ctx, req); err != nil {
		return err
	}
	e.mu.Lock()
	e.closedReport = closeID
	e.mu.Unlock()
	return nil
}

// This receipt relies on Core's explicit cancellation, never on an unavailable
// source, a timeout or a locally inferred delivery outcome.
func (e *Engine) closeCancelledReport(ctx context.Context, w config.Workflow, key conversation.Key, s *conversation.Session, r *conversation.Run) (bool, error) {
	if !r.CancelRequested {
		return false, nil
	}
	meta, err := contract(*s, *r)
	if meta.Report == nil {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	card, err := loadReportCard()
	if err != nil {
		return true, err
	}
	env, err := protectedContract(s, r, w, key)
	if err != nil || s.ExternalKey != key.External() || r.SessionID != s.ID || !reportInputBound(w, env, card) {
		return true, errReportBinding
	}
	a, err := reportAssignment(env, card, e.SourceID)
	if err != nil {
		return true, err
	}
	if a.ReportJob == nil {
		return false, nil
	}
	err = e.closeReport(ctx, card, env.Report, a, "cancelled", r.ID)
	if err == nil {
		e.mu.Lock()
		if p, ok := e.pending[key]; ok && p.Envelope.Report != nil && p.Envelope.Report.Job == card.Job {
			delete(e.pending, key)
		}
		e.mu.Unlock()
	}
	return true, err
}

// An acknowledgement may be lost while a previously dispatched child appears
// in Core. Reconcile from the sealed close even if that new snapshot no longer
// selects the cancelled predecessor. Other workflows need no report journal.
func (e *Engine) resumeReportClose(ctx context.Context, w config.Workflow, key conversation.Key, snapshot conversation.Snapshot) error {
	for _, s := range slices.Backward(snapshot.Sessions) {
		if s.ExternalKey != key.External() {
			continue
		}
		for _, r := range slices.Backward(s.Runs) {
			env, err := contract(s, r)
			if err != nil || env.Report == nil || env.AccessContext == nil || env.AccessContext.Assignment == nil {
				continue
			}
			raw, err := agentcontract.Decode(*env.AccessContext.Assignment)
			if err != nil || raw.ReportJob == nil {
				continue
			}
			card, err := loadReportCard()
			if err != nil {
				return err
			}
			if env.Report.Job != card.Job {
				continue
			}
			j, err := reportAuthorityJournal(card, env.Report)
			if err != nil {
				return err
			}
			event, err := j.AuthorityClose(ctx)
			_ = j.File.Close()
			if err != nil || event.Action == "" {
				return err
			}
			env, err = protectedContract(&s, &r, w, key)
			if err != nil || !reportInputBound(w, env, card) {
				return errReportBinding
			}
			a, err := reportAssignment(env, card, e.SourceID)
			if err != nil {
				return err
			}
			if event.Digest != a.ReportJob.BindingSHA256 || event.Source != a.Delivery.Source || event.Connector != a.Delivery.Connector {
				return errReportBinding
			}
			return e.sendReportClose(ctx, card, event)
		}
	}
	return nil
}
