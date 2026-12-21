package service

import (
	"context"
	"os"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

// Only one registered report card is served by a receiver. The cache locates
// its accepted run. Core is queried again for the live state on each witness.
type acceptedReport struct {
	env          conversation.Envelope
	session, run string
}

func liveReportRun(r conversation.Run) bool {
	return !r.CancelRequested && (r.Status == "accepted" || r.Status == "starting" || r.Status == "running" || r.Status == "finalizing")
}

func (e *Engine) submitReport(ctx context.Context, p pending) (conversation.Accepted, error) {
	e.mu.Lock()
	e.submittingReport = &p
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		if e.submittingReport == &p {
			e.submittingReport = nil
		}
		e.mu.Unlock()
	}()
	got, err := e.API.Submit(ctx, p.Workflow, p.Envelope, p.Messages, p.Session, p.Run, p.Predecessor)
	if err == nil {
		e.mu.Lock()
		e.currentReport = acceptedReport{p.Envelope, got.SessionID, got.RunID}
		e.mu.Unlock()
	}
	return got, err
}

// Core's distinct report-stage witness attests an in-flight successor or a
// registered live run. The ordinary initial/Google audience check is separate.
func (e *Engine) confirmReportStage(ctx context.Context, a agentcontract.Assignment) error {
	if a.ReportJob == nil || a.Verify(os.Getenv("ORPHEUS_AUDIENCE_SECRET"), time.Now()) != nil {
		return errReportBinding
	}
	card, err := loadReportCard()
	if err != nil || card.Job != a.ReportJob.JobID.String() || card.Actor != a.Author.ID || card.Channel != a.Delivery.Chat || card.Thread != a.Delivery.Thread || a.Delivery.Source != e.SourceID || a.Delivery.Connector != "mattermost" {
		return errReportBinding
	}
	key := conversation.Key{Source: e.SourceID, Workflow: card.Workflow, Channel: card.Channel, Root: card.Thread}
	w, err := e.corporateRoute(card.Channel, a.Audience.ChannelType)
	if err != nil {
		return err
	}
	e.mu.Lock()
	p, active := e.submittingReport, e.currentReport
	e.mu.Unlock()
	matches := func(env conversation.Envelope) bool {
		return env.AccessContext != nil && env.AccessContext.InvocationID == a.InvocationID && env.Key() == key
	}
	admitting := p != nil && matches(p.Envelope) && a.ReportJob.PreviousInvocationID != nil
	var env conversation.Envelope
	if admitting {
		// Core requests the successor witness before returning its run ID.
		// This window exists only during the original Submit call; a frozen
		// request with an unknown HTTP outcome is not an active submission.
		parent := p.reportParent
		if parent == nil || parent.run != p.Predecessor || p.Predecessor == "" || parent.session == "" || p.Predecessor != p.Envelope.Predecessor {
			return errReportBinding
		}
		prior, err := reportAssignment(parent.env, card, e.SourceID)
		if err != nil || prior.ReportJob == nil || prior.InvocationID != *a.ReportJob.PreviousInvocationID || prior.ReportJob.BindingSHA256 != a.ReportJob.BindingSHA256 {
			return errReportBinding
		}
		prev, err := e.API.Run(ctx, parent.session, p.Predecessor)
		if err != nil {
			return err
		}
		if prev.ID != p.Predecessor || prev.SessionID != parent.session || !prev.Terminal() || prev.CancelRequested || prev.Status == "cancelled" {
			return errReportStage
		}
		env = p.Envelope
	} else {
		if !matches(active.env) {
			snap, err := e.API.Snapshot(ctx, key)
			if err != nil {
				return err
			}
			active = acceptedReport{}
			for _, s := range snap.Sessions {
				if s.ExternalKey != key.External() {
					continue
				}
				for _, r := range s.Runs {
					if r.SessionID != s.ID || !liveReportRun(r) {
						continue
					}
					candidate, err := protectedContract(&s, &r, *w, key)
					if err != nil || !matches(candidate) {
						continue
					}
					if active.run != "" {
						return errReportBinding
					}
					active = acceptedReport{candidate, s.ID, r.ID}
				}
			}
		}
		if active.run == "" || active.session == "" {
			return errReportStage
		}
		r, err := e.API.Run(ctx, active.session, active.run)
		if err != nil {
			return err
		}
		if r.ID != active.run || r.SessionID != active.session || !liveReportRun(r) {
			return errReportStage
		}
		env = active.env
	}
	signed, err := reportAssignment(env, card, e.SourceID)
	if err != nil || signed.Confirmation.Digest != a.Confirmation.Digest || !reportInputBound(*w, env, card) || !reportMethodInputBound(env, card) || frozenAssignmentContext(env, *w, signed) != nil {
		return errReportBinding
	}
	if err = e.reportRoute(ctx, env, signed); err != nil {
		return err
	}
	if _, err = e.reportCommand(ctx, card, env); err != nil {
		return err
	}
	if env.Report.Storage == "" {
		return errReportBinding
	}
	if err = checkReportWriter(ctx, card, env.Report, signed); err != nil {
		return err
	}
	if prior := env.Report.Prior; prior != nil {
		post, err := e.MM.Post(ctx, prior.Post)
		if err != nil {
			return err
		}
		producer := *env.Report
		producer.Number--
		producer.Prior = nil
		original := env
		original.Report = &producer
		publisher := &delivery.Publisher{Posts: []mattermost.Post{post}}
		got, artifact, err := e.reportReceipt(ctx, publisher, original, conversation.Run{ID: prior.Run, SessionID: prior.Session})
		if err != nil {
			return err
		}
		if got == nil || *got != *prior || artifact.Name != reportjob.CheckpointName {
			return errReportBinding
		}
	}
	if admitting {
		e.mu.Lock()
		stillSubmitting := e.submittingReport == p
		e.mu.Unlock()
		prev, err := e.API.Run(ctx, p.reportParent.session, p.Predecessor)
		if err != nil {
			return err
		}
		if !prev.Terminal() || prev.Status == "cancelled" || prev.CancelRequested || prev.ID != p.Predecessor || prev.SessionID != p.reportParent.session || !stillSubmitting {
			return errReportStage
		}
	} else {
		// Cancellation while the native command/receipt was being checked wins.
		run, err := e.API.Run(ctx, active.session, active.run)
		if err != nil {
			return err
		}
		if run.ID != active.run || run.SessionID != active.session || !liveReportRun(run) {
			return errReportStage
		}
		e.mu.Lock()
		e.currentReport = active
		e.mu.Unlock()
	}
	return checkReportWriter(ctx, card, env.Report, signed)
}
