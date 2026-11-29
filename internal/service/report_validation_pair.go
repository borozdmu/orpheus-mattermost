package service

import (
	"context"
	"slices"
	"strings"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

type validationStop struct {
	env        conversation.Envelope
	run        conversation.Run
	assignment agentcontract.Assignment
}

// Read the exact old Core contracts, the original native receipt and both
// independently completed hooks. The source program's broad error class alone
// is never a reason to issue an upload or to run another attempt.
func (e *Engine) validationPair(ctx context.Context, w config.Workflow, key conversation.Key, card reportjob.Card, snap conversation.Snapshot, posts *delivery.Publisher, a reportjob.ChainedApproval, method *reportjob.MethodRevision, registeredRun string) (reportjob.PublicationEvent, error) {
	var empty reportjob.PublicationEvent
	var stops [2]validationStop
	var producerInvocation string
	for _, session := range snap.Sessions {
		for _, run := range session.Runs {
			env, err := contract(session, run)
			if err == nil && env.Report != nil && env.Report.Job == card.Job && !run.Terminal() {
				return empty, errReportBinding
			}
			if run.ID == a.CheckpointRun {
				if producerInvocation != "" || err != nil || env.Report == nil || env.Report.Job != card.Job || env.Report.Number+1 != a.Stage ||
					run.SessionID != session.ID || run.Status != "completed" || run.CancelRequested || session.ExternalKey != key.External() {
					return empty, errReportBinding
				}
				producer, err := reportAssignment(env, card, e.SourceID)
				if err != nil || producer.ReportJob == nil {
					return empty, errReportBinding
				}
				producerInvocation = producer.InvocationID.String()
			}
			if err != nil || env.Report == nil || env.Report.Job != card.Job || env.Report.Number < a.Stage {
				continue
			}
			s := env.Report
			if registeredRun != "" && run.ID == registeredRun && s.Number == a.Stage && s.Attempt == 0 && !s.Diagnostic && s.Method != nil && s.Method.Match(*method) {
				continue
			}
			if s.Number != a.Stage || s.Attempt < 0 || s.Attempt > 1 || stops[s.Attempt].run.ID != "" ||
				run.ID != [2]string{a.FirstStoppedRun, a.StoppedRun}[s.Attempt] || session.ExternalKey != key.External() ||
				run.SessionID != session.ID || session.SandboxState != "deleted" || !cleanValidationStop(run) {
				return empty, errReportBinding
			}
			env, err = protectedContract(&session, &run, w, key)
			if err != nil || !s.Valid(card) || !reportInputBound(w, env, card) || !reportMethodInputBound(env, card) ||
				s.Method == nil || !s.Method.Match(*method.Previous) || s.Recovery != "" || s.LateSourceRetry ||
				s.StoppedResultSHA != "" || s.Storage == "" || s.Prior == nil || s.Prior.Run != a.CheckpointRun ||
				s.Prior.SHA != a.Checkpoint || s.Prior.Position != a.Position || (s.Attempt == 1) != s.Diagnostic {
				return empty, errReportBinding
			}
			grant, err := reportAssignment(env, card, e.SourceID)
			if err != nil || grant.ReportJob == nil || grant.ReportJob.PreviousInvocationID == nil {
				return empty, errReportBinding
			}

			out, _, err := e.reportReceipt(ctx, posts, env, run)
			if err != nil {
				return empty, err
			}
			if out != nil {
				return empty, errReportBinding
			}
			stops[s.Attempt] = validationStop{env, run, grant}
		}
	}
	first, last := stops[0], stops[1]
	if first.run.ID == "" || last.run.ID == "" || first.run.SessionID == last.run.SessionID ||
		producerInvocation != first.assignment.ReportJob.PreviousInvocationID.String() || first.env.Predecessor != a.CheckpointRun || last.env.Predecessor != first.run.ID || last.env.Report.RetryRun != first.run.ID ||
		*last.assignment.ReportJob.PreviousInvocationID != first.assignment.InvocationID ||
		first.assignment.ReportJob.BindingSHA256 != last.assignment.ReportJob.BindingSHA256 ||
		first.env.Report.Storage != last.env.Report.Storage || *first.env.Report.Prior != *last.env.Report.Prior ||
		first.env.Anchor != last.env.Anchor || first.env.Anchor != method.Original ||
		first.env.Revision != last.env.Revision || first.env.AccessProof.ProjectionDigest != last.env.AccessProof.ProjectionDigest ||
		!slices.Equal(first.env.AccessProof.AudienceSubjects, last.env.AccessProof.AudienceSubjects) ||
		!slices.Equal(first.env.Request.Files, last.env.Request.Files) || first.run.FinishedAt.After(*last.run.Hooks[0].StartedAt) {
		return empty, errReportBinding
	}
	matching := 0
	for _, p := range posts.Posts {
		if p.UserID == card.Actor && p.ChannelID == card.Channel && p.Root() == card.Thread && p.DeleteAt == 0 && strings.TrimSpace(p.Message) == a.Command(e.Bot.Username) {
			matching++
		}
	}
	if matching != 1 {
		return empty, errReportBinding
	}
	post, err := e.MM.Post(ctx, method.Post)
	if err != nil {
		return empty, err
	}
	roster, err := e.MM.Audience(ctx, key.Channel)
	if err != nil {
		return empty, err
	}
	if !slices.Equal(roster, last.env.AccessProof.AudienceSubjects) {
		return empty, errReportBinding
	}
	if post.UserID != card.Actor || post.Root() != card.Thread || post.ChannelID != card.Channel || post.EditAt != 0 || post.DeleteAt != 0 ||
		post.CreateAt <= last.run.FinishedAt.UnixMilli() || post.Message != a.Command(e.Bot.Username) || !slices.Equal(post.FileIDs, []string{method.File}) {
		return empty, errReportBinding
	}
	req := reportRequest{e: e, w: w, env: first.env, card: card}
	if _, err := req.checkpointReceipt(ctx, snap, posts); err != nil {
		return empty, err
	}
	return reportjob.PublicationEvent{Stage: a.Stage, Action: "validation-method-link", Run: last.run.ID, Former: last.assignment.InvocationID.String(),
		Digest: last.assignment.Confirmation.Digest, FirstRun: first.run.ID, FirstAssignment: first.assignment.Confirmation.Digest, ValidationBinding: first.assignment.ReportJob.BindingSHA256,
		PriorRun: a.CheckpointRun, PriorSHA: a.Checkpoint}, nil
}

func cleanValidationStop(r conversation.Run) bool {
	if r.Status != "failed" || r.Error != "hook_failed" || r.CancelRequested || r.StopReason != "" ||
		r.StopMethod != "" || r.FinalMessageID != "" || r.FinishedAt == nil || len(r.Hooks) != 1 {
		return false
	}
	h := r.Hooks[0]
	return h.Name == "before_run" && h.Status == "failed" && h.Error == "hook_failed" && h.ExitCode != nil && *h.ExitCode == 1 &&
		h.Signal == nil && h.Completeness == "complete" && h.Output == sourceValidationFailure &&
		h.StartedAt != nil && h.DeadlineAt != nil && h.FinishedAt != nil && h.StartedAt.Before(*h.FinishedAt) &&
		h.FinishedAt.Before(*h.DeadlineAt) && !h.FinishedAt.After(*r.FinishedAt)
}
