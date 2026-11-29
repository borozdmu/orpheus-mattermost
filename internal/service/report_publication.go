package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

var openPublication = reportjob.OpenPublication

func reportStorage(card reportjob.Card, existing string) (string, error) {
	j, err := openPublication(card)
	if err != nil {
		return "", err
	}
	if err = j.File.Close(); err != nil {
		return "", err
	}
	storage := j.Approval.Registration()
	if existing != "" && existing != storage {
		return "", errReportBinding
	}
	return storage, nil
}

func (x *reportRequest) recordPublication(ctx context.Context, action, digest string) error {
	journal, err := x.transferJournal()
	if err != nil {
		return err
	}
	defer func() { _ = journal.File.Close() }()
	return journal.Record(ctx, x.fileEvent(action, digest))
}

func (x *reportRequest) transferJournal() (*reportjob.Publication, error) {
	j, err := reportAuthorityJournal(x.card, x.env.Report)
	if err != nil {
		return nil, err
	}
	if x.env.Report.Recovery != "" && x.env.Report.Recovery != j.Approval.Digest() {
		_ = j.File.Close()
		return nil, errReportBinding
	}
	return j, nil
}

func (x *reportRequest) fileEvent(action, sha string) reportjob.PublicationEvent {
	return reportjob.PublicationEvent{Stage: x.env.Report.Number, Run: x.run.ID, Invocation: x.assignment.InvocationID.String(), Action: action, Digest: sha}
}

// Only a separately reviewed historical absence can cover a stage that
// predates this ledger. A missing terminal output is never that evidence.
func historicalRecovery(env conversation.Envelope, run conversation.Run, a agentcontract.Assignment, approval reportjob.RecoveryApproval, card reportjob.Card, now time.Time) bool {
	s := env.Report
	if s == nil || !s.Diagnostic || s.Attempt != 1 || s.Recovery != "" || s.Storage != "" || s.Prior == nil || s.Method == nil ||
		run.Status != "failed" || run.CancelRequested || run.Error != "service_credentials_expired" || run.FinishedAt == nil || len(run.Hooks) != 1 {
		return false
	}
	h := run.Hooks[0]
	if h.Name != "before_run" || h.Status != "failed" || h.Completeness != "unavailable" || h.Output != "" || h.StartedAt == nil || h.FinishedAt == nil || h.DeadlineAt == nil ||
		!h.FinishedAt.After(*h.StartedAt) || !h.FinishedAt.Before(*h.DeadlineAt) {
		return false
	}
	return approval.Valid(card) && !now.Before(approval.Approved) && now.Before(approval.Expires) &&
		approval.Run == run.ID && approval.Session == run.SessionID && approval.Invocation == a.InvocationID.String() &&
		approval.Assignment == a.Confirmation.Digest && approval.Stage == s.Number && approval.Original == s.Method.Original && approval.Upgrade == s.Method.Post &&
		approval.Method == s.Method.To && approval.Checkpoint == s.Prior.SHA && approval.CheckpointPost == s.Prior.Post && approval.Position == s.Prior.Position &&
		!approval.RestoreFirst.Before(*h.StartedAt) && !approval.CRM.After(*h.FinishedAt) && !approval.Revoked.Before(*run.FinishedAt)
}

func claimRecovery(ctx context.Context, card reportjob.Card, stage reportjob.Stage, invocation string) error {
	journal, err := openPublication(card)
	if err != nil {
		return err
	}
	defer func() { _ = journal.File.Close() }()
	a := journal.Approval
	if a.Digest() != stage.Recovery || time.Now().Before(a.Approved) || !time.Now().Before(a.Expires) || stage.RetryRun != a.Run {
		return errors.New("recovery approval changed")
	}
	return journal.Record(ctx, reportjob.PublicationEvent{Stage: stage.Number, Run: a.Run, Invocation: invocation, Action: "claim", Digest: a.Digest()})
}

// The signed program returned 75 and the complete trusted hook stopped before
// inspecting its outbox. Submission or any other output is not this witness.
func recoveredCalculationRetry(env conversation.Envelope, run conversation.Run) bool {
	s := env.Report
	if s == nil || s.Recovery == "" || s.Storage == "" || s.Attempt != 2 || s.Diagnostic || s.Prior == nil ||
		run.FinishedAt == nil || len(run.Hooks) != 1 {
		return false
	}
	return signedPreUploadStop(env, run)
}

func signedPreUploadStop(env conversation.Envelope, run conversation.Run) bool {
	if run.Status != "failed" || run.CancelRequested || run.FinishedAt == nil || len(run.Hooks) != 1 {
		return false
	}
	h := run.Hooks[0]
	if h.Name != "before_run" || h.Status != "failed" || h.Completeness != "complete" ||
		h.StartedAt == nil || h.FinishedAt == nil || h.DeadlineAt == nil || !h.FinishedAt.After(*h.StartedAt) ||
		!h.FinishedAt.Before(*h.DeadlineAt) || h.FinishedAt.After(*run.FinishedAt) {
		return false
	}
	output := h.Output
	for _, prefix := range []string{"report-calculation-v1 schema_data_service_unavailable\n", "report-calculation-v1 sources_data_service_unavailable\n"} {
		if rest, ok := strings.CutPrefix(output, prefix); ok {
			output = rest
			break
		}
	}
	witness, rest, ok := strings.Cut(output, "\n")
	return ok && rest == "Mattermost file hook failed: stage=report_calculation; validation failed: report calculation did not finish this stage\n" &&
		strings.HasPrefix(witness, "report-retry-v1 ") && reportHookWitness(env, run, "retry-before-upload", "report-retry-v1")
}

func secondMethodBoundary(env conversation.Envelope, run conversation.Run) bool {
	s := env.Report
	if s == nil || s.Storage == "" || s.Recovery != "" || s.Method == nil || s.Method.Previous != nil ||
		s.Number <= s.Method.First || !completeCalculationFailure(env, run, "report-calculation-v1 marker_size_rejected\nMattermost file hook failed: stage=report_calculation; validation failed: report calculation did not finish this stage\n") {
		return false
	}
	return !run.Hooks[0].FinishedAt.After(*run.FinishedAt)
}

func chainedMethodBoundary(env conversation.Envelope, run conversation.Run, cause string) bool {
	s := env.Report
	if s == nil || s.Storage == "" || s.Recovery != "" || s.Diagnostic || s.Method == nil || s.Method.Previous == nil ||
		s.Number <= s.Method.First || s.Prior == nil || run.Status != "failed" || run.CancelRequested ||
		run.FinishedAt == nil || len(run.Hooks) != 1 || (cause != "marker_size_rejected" && cause != "unresolved_history_order_site") {
		return false
	}
	h := run.Hooks[0]
	return h.Name == "before_run" && h.Status == "failed" && h.Completeness == "complete" &&
		h.StartedAt != nil && h.FinishedAt != nil && h.DeadlineAt != nil && h.FinishedAt.After(*h.StartedAt) &&
		h.FinishedAt.Before(*h.DeadlineAt) && !h.FinishedAt.After(*run.FinishedAt) &&
		h.Output == "report-calculation-v1 "+cause+"\nMattermost file hook failed: stage=report_calculation; validation failed: report calculation did not finish this stage\n"
}

// The Linux hook attempted its only connection but getaddrinfo returned
// EAI_AGAIN before it could send the request. A signed attempt alone is
// ambiguous. The ledger must independently fence the old writer before Submit.
func preconnectSubmissionFailure(env conversation.Envelope, run conversation.Run) bool {
	s := env.Report
	if s == nil || s.Storage == "" || s.Recovery != "" || s.Method != nil && s.Number == s.Method.First || len(run.Hooks) != 1 {
		return false
	}
	witness, tail, ok := strings.Cut(run.Hooks[0].Output, "\n")
	const failure = "Mattermost file hook failed: stage=report_submission; URLError: gaierror: errno=-3; DNS lookup failed\n"
	return ok && tail == failure && len(witness) == len("report-submission-v1 ")+64 &&
		completeCalculationFailure(env, run, witness+"\n"+failure) &&
		!run.Hooks[0].FinishedAt.After(*run.FinishedAt) &&
		reportHookWitness(env, run, "attempted-submission", "report-submission-v1")
}

func transferReportWriter(ctx context.Context, card reportjob.Card, prev conversation.Envelope, run conversation.Run, assignment agentcontract.Assignment, invocation, action string) error {
	journal, err := openPublication(card)
	if err != nil {
		return err
	}
	defer func() { _ = journal.File.Close() }()
	s := prev.Report
	if journal.Approval.Registration() != s.Storage || s.Prior == nil {
		return errReportBinding
	}
	event := reportjob.PublicationEvent{Stage: s.Number, Run: run.ID, Invocation: invocation,
		Action: action, Digest: assignment.Confirmation.Digest, Former: assignment.InvocationID.String(),
		PriorRun: s.Prior.Run, PriorSHA: s.Prior.SHA}
	if action == "method-link" || action == "checkpoint-retry" || action == "source-handoff" {
		return journal.PrepareMethodLink(ctx, event)
	}
	return journal.Record(ctx, event)
}

func handoffRecovery(ctx context.Context, card reportjob.Card, prev conversation.Envelope, run conversation.Run, assignment agentcontract.Assignment, invocation string) error {
	journal, err := openPublication(card)
	if err != nil {
		return err
	}
	defer func() { _ = journal.File.Close() }()
	if prev.Report.Storage != journal.Approval.Registration() || prev.Report.Recovery != journal.Approval.Digest() {
		return errReportBinding
	}
	// The positive old opening and absence of an external result must still
	// hold under the very lock that removes the former writer's authority.
	return journal.Record(ctx, reportjob.PublicationEvent{Stage: prev.Report.Number, Run: run.ID, Invocation: invocation,
		Action: "handoff", Digest: assignment.Confirmation.Digest})
}

// The receipt for the completed writer and the unclaimed next stage are
// checked under one lock for both possible admissions.
func reserveCheckpointSuccessor(ctx context.Context, card reportjob.Card, prev conversation.Envelope, run conversation.Run, a agentcontract.Assignment, out reportjob.Output, inv string, replacement bool) error {
	j, err := openPublication(card)
	if err != nil {
		return err
	}
	defer func() { _ = j.File.Close() }()
	if prev.Report.Storage != j.Approval.Registration() || out.Run != run.ID || out.Session != run.SessionID {
		return errReportBinding
	}
	v := reportjob.PublicationEvent{Stage: prev.Report.Number + 1, Run: run.ID, Former: a.InvocationID.String(), Invocation: inv, Digest: a.Confirmation.Digest, PriorRun: out.Run, PriorSHA: out.SHA, Action: "checkpoint-continue"}
	if replacement {
		v.Action = "checkpoint-link"
		return j.PrepareMethodLink(ctx, v)
	}
	return j.Record(ctx, v)
}
