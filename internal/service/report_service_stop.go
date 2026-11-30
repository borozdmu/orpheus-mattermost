package service

import (
	"context"
	"errors"
	"os"
	"slices"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

var loadServiceStop = reportjob.LoadServiceStop

// Core's public error covers multiple services and reasons. Only a separately
// confirmed interruption of the Google audience check may select this retry.
func serviceStopEvidence(ctx context.Context, w config.Workflow, card reportjob.Card, env conversation.Envelope, r conversation.Run, session *conversation.Session, a agentcontract.Assignment) (string, error) {
	s := env.Report
	if s == nil || s.Number < 2 || s.Attempt != 0 || s.Diagnostic || s.Storage == "" || s.Recovery != "" ||
		s.Prior == nil || env.Predecessor != s.Prior.Run || s.Method == nil || s.Number <= s.Method.First || a.ReportJob == nil ||
		a.ReportJob.PreviousInvocationID == nil || !slices.Contains(w.Services, "kord") ||
		session == nil || session.ID != r.SessionID || session.SandboxState != "deleted" || r.Status != "failed" || r.Error != "service_credentials_expired" || r.CancelRequested ||
		r.Phase != "" || r.StopReason != "" || r.StopMethod != "" || r.FinalMessageID != "" || r.FinishedAt == nil || len(r.Hooks) != 1 {
		return "", nil
	}
	h := r.Hooks[0]
	if h.Name != "before_run" || h.Status != "failed" || h.Error != r.Error || h.Completeness != "unavailable" ||
		h.Output != "" || h.ExitCode != nil || h.Signal != nil || h.StartedAt == nil || h.FinishedAt == nil || h.DeadlineAt == nil ||
		!h.FinishedAt.After(*h.StartedAt) || !h.FinishedAt.Before(*h.DeadlineAt) || h.FinishedAt.After(*r.FinishedAt) {
		return "", nil
	}
	doc, err := loadServiceStop(r.ID)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if doc.Schema == reportjob.RetiredGoogleSchema {
		if !slices.Contains(session.Services, "marketing-google") || !slices.Contains(session.Services, "kord") {
			return "", errReportBinding
		}
	} else if !slices.Contains(w.Services, "marketing-google") {
		return "", nil
	}
	if !doc.Matches(card, *s, r.SessionID, r.ID, a.InvocationID.String(), a.Confirmation.Digest, a.ReportJob.BindingSHA256, *h.StartedAt, *r.FinishedAt) {
		return "", errReportBinding
	}
	journal, err := reportAuthorityJournal(card, s)
	if err != nil {
		return "", err
	}
	defer func() { _ = journal.File.Close() }()
	incoming := reportjob.PublicationEvent{Stage: s.Number, Run: env.Predecessor, Invocation: a.InvocationID.String(), Action: "job-submit",
		Former: a.ReportJob.PreviousInvocationID.String(), Digest: a.ReportJob.BindingSHA256,
		Connector: a.Delivery.Connector, Source: a.Delivery.Source}
	if err := journal.CheckAuthorityDispatch(ctx, incoming); err != nil {
		return "", err
	}
	return doc.Digest(), nil
}
