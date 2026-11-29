package service

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

var loadUploadAudit = reportjob.LoadUploadAudit

func uploadStopReason(env conversation.Envelope, run conversation.Run) string {
	s := env.Report
	if s == nil || s.Prior == nil || s.Storage == "" || s.Recovery != "" || s.Attempt != 0 || s.Diagnostic || s.Method != nil && s.Number <= s.Method.First ||
		run.Status != "failed" || run.Error != "hook_failed" || run.CancelRequested || run.StopReason != "" || run.StopMethod != "" || run.FinalMessageID != "" || run.FinishedAt == nil || len(run.Hooks) != 1 {
		return ""
	}
	h := run.Hooks[0]
	if h.Name != "before_run" || h.Status != "failed" || h.Error != "hook_failed" || h.Signal != nil || h.ExitCode == nil || *h.ExitCode != 1 || h.Completeness != "complete" ||
		h.StartedAt == nil || h.DeadlineAt == nil || h.FinishedAt == nil || !h.FinishedAt.After(*h.StartedAt) || !h.FinishedAt.Before(*h.DeadlineAt) ||
		h.FinishedAt.After(*run.FinishedAt) || !reportHookWitness(env, run, "attempted-submission", "report-submission-v1") {
		return ""
	}
	witness, tail, ok := strings.Cut(h.Output, "\n")
	if !ok || !strings.HasPrefix(witness, "report-submission-v1 ") || len(witness) != len("report-submission-v1 ")+64 {
		return ""
	}
	const last = "Mattermost file hook failed: stage=report_submission; HTTPError: HTTP 503\n"
	const stopped = "report-http-v1 result upload-not-started 503\n"
	const confirmed = "report-http-v1 result upload-confirmed 503\n"
	switch tail {
	case confirmed + last, confirmed + confirmed + last, stopped + confirmed + last:
		return "confirmed"
	case "report-http-v1 result result 503\n" + last:
		return "audited"
	case stopped + last, stopped + stopped + last:
		return "unstarted"
	default:
		return ""
	}
}

// A hook's HTTP status never proves the external outcome. The receiver must
// also have recorded the safe boundary, or the installed historical receiver
// must be covered by the separately authenticated audit of this exact run.
func stoppedUpload(ctx context.Context, card reportjob.Card, env conversation.Envelope, run conversation.Run, a agentcontract.Assignment) (reportjob.PublicationEvent, error) {
	var zero reportjob.PublicationEvent
	reason := uploadStopReason(env, run)
	if reason == "" || a.ReportJob == nil {
		return zero, nil
	}
	req := reportRequest{card: card, env: env, run: run, assignment: a}
	j, err := req.transferJournal()
	if err != nil {
		return zero, err
	}
	defer func() { _ = j.File.Close() }()
	boundary, err := j.UploadBoundary(ctx, req.fileEvent("open", a.Confirmation.Digest))
	if err != nil {
		return zero, err
	}
	result := boundary.Digest
	link := reportjob.PublicationEvent{Action: "upload-handoff", Stage: env.Report.Number, Run: run.ID, Former: a.InvocationID.String(), Digest: a.Confirmation.Digest, PriorRun: env.Report.Prior.Run, PriorSHA: env.Report.Prior.SHA}
	switch boundary.Action {
	case "upload-handoff":
		result = boundary.ResultSHA
		link.Invocation = boundary.Invocation
	case "upload":
		if reason != "audited" {
			return zero, nil
		}
	case "publish-not-started":
		if reason != "confirmed" {
			return zero, nil
		}
	case "upload-not-started":
		if reason != "unstarted" {
			return zero, nil
		}
	default:
		return zero, nil
	}
	link.ResultSHA = result
	link.File, link.Name, link.Size = boundary.File, boundary.Name, boundary.Size
	if (reason == "confirmed") != (link.File != "") {
		return zero, errReportBinding
	}
	if reason == "audited" {
		doc, err := loadUploadAudit(run.ID)
		if errors.Is(err, os.ErrNotExist) {
			return zero, nil
		}
		if err != nil {
			return zero, err
		}
		if !doc.Matches(card, *env.Report, run.ID, a.InvocationID.String(), a.Confirmation.Digest, a.ReportJob.BindingSHA256, env.Anchor, result, *run.FinishedAt, time.Now()) {
			return zero, errReportBinding
		}
		link.AuditSHA = doc.Digest()
	}
	if boundary.Action == "upload-handoff" && link != boundary {
		return zero, errReportBinding
	}
	return link, nil
}

func prepareUploadHandoff(ctx context.Context, card reportjob.Card, s *reportjob.Stage, v reportjob.PublicationEvent) error {
	j, err := reportAuthorityJournal(card, s)
	if err != nil {
		return err
	}
	defer func() { _ = j.File.Close() }()
	return j.PrepareMethodLink(ctx, v)
}
