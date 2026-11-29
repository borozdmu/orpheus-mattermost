package service

import (
	"context"
	"slices"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

// Only this reviewed program previously lost its typed catalog diagnostics.
// Current hooks give unclassified failures from this program a distinct label.
var legacyCatalogMethod = "55c23ed814803ef337f3d8d6ca620595a33803bb1b13ce2388d406e141c0ba5f"

func legacyCatalogStop(env conversation.Envelope, r conversation.Run) bool {
	s := env.Report
	if s == nil || s.Method == nil || s.Method.To != legacyCatalogMethod || s.Number <= s.Method.First || s.Prior == nil ||
		s.Storage == "" || s.Diagnostic || s.Recovery != "" || s.Attempt != 1 || s.RetryRun != env.Predecessor || !reportjob.GUID(s.RetryRun) ||
		r.Status != "failed" || r.CancelRequested || r.FinishedAt == nil || len(r.Hooks) != 1 {
		return false
	}
	h := r.Hooks[0]
	return h.Name == "before_run" && h.Status == "failed" && h.Completeness == "complete" && h.StartedAt != nil && h.FinishedAt != nil && h.DeadlineAt != nil &&
		h.FinishedAt.After(*h.StartedAt) && h.FinishedAt.Before(*h.DeadlineAt) && !h.FinishedAt.After(*r.FinishedAt) &&
		h.Output == "report-calculation-v1 source_validation\nMattermost file hook failed: stage=report_calculation; validation failed: report calculation did not finish this stage\n"
}

// The earlier attempt's signed pre-upload stop is a separate statement.
// A generic source error alone never establishes a transient outage.
func (e *Engine) catalogRetryPredecessor(ctx context.Context, w config.Workflow, key conversation.Key, card reportjob.Card, snap conversation.Snapshot, p *delivery.Publisher, latest conversation.Envelope, last conversation.Run) (*reportjob.PublicationEvent, error) {
	for _, session := range snap.Sessions {
		for _, r := range session.Runs {
			if r.ID != latest.Report.RetryRun {
				continue
			}
			if r.SessionID != session.ID || session.ID == last.SessionID || session.ExternalKey != key.External() {
				return nil, errReportBinding
			}
			prev, err := protectedContract(&session, &r, w, key)
			if err != nil || !reportInputBound(w, prev, card) || prev.Report == nil || !signedPreUploadStop(prev, r) || r.FinishedAt.After(*last.Hooks[0].StartedAt) {
				return nil, errReportBinding
			}
			a, b := prev.Report, latest.Report
			if a.Method == nil || !a.Method.Match(*b.Method) || a.Prior == nil || *a.Prior != *b.Prior || a.Number != b.Number || a.Card != b.Card || a.Job != b.Job ||
				a.Attempt != 0 || a.Diagnostic || a.Recovery != "" || a.RetryRun != "" || a.Storage != b.Storage ||
				prev.Predecessor != a.Prior.Run || prev.Anchor != latest.Anchor || prev.Revision != latest.Revision || prev.AccessContext.Subject != latest.AccessContext.Subject ||
				prev.AccessProof.ProjectionDigest != latest.AccessProof.ProjectionDigest || !slices.Equal(prev.AccessProof.AudienceSubjects, latest.AccessProof.AudienceSubjects) ||
				!slices.Equal(prev.Request.Files, latest.Request.Files) {
				return nil, errReportBinding
			}
			assignment, err := reportAssignment(prev, card, e.SourceID)
			if err != nil {
				return nil, err
			}
			receipt, _, err := e.reportReceipt(ctx, p, prev, r)
			if err != nil {
				return nil, err
			}
			if receipt != nil {
				return nil, errReportBinding
			}
			return &reportjob.PublicationEvent{Stage: a.Number, Run: r.ID, Invocation: assignment.InvocationID.String(), Digest: assignment.Confirmation.Digest}, nil
		}
	}
	return nil, errReportBinding
}
