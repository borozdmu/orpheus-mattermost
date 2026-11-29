package service

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

// Select the first native, successfully posted checkpoint after the author's
// exact command. Wall-clock comparisons use Mattermost timestamps from the same
// thread. Equal timestamps do not establish an order.
func (e *Engine) checkpointMethod(ctx context.Context, w config.Workflow, card reportjob.Card, prev conversation.Envelope, run conversation.Run, snap conversation.Snapshot, p *delivery.Publisher, original mattermost.Post, out reportjob.Output) (*reportjob.MethodRevision, bool, error) {
	u := prev.Report.Method
	if u == nil || u.Previous == nil || prev.Report.Storage == "" || prev.Report.Prior == nil || run.Status != "completed" {
		return nil, false, nil
	}
	a, err := loadChainedApproval(card, u)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !a.AfterCheckpoint() {
		return nil, false, nil
	}
	if !a.Valid(card, u) {
		return nil, true, errReportBinding
	}
	if prev.Report.Number <= a.Stage {
		return nil, true, nil
	}
	var consent *mattermost.Post
	for _, post := range p.Posts {
		if post.UserID != card.Actor || post.ChannelID != card.Channel || post.Root() != card.Thread || post.DeleteAt != 0 || strings.TrimSpace(post.Message) != a.Command(e.Bot.Username) {
			continue
		}
		if consent != nil || post.EditAt != 0 || post.ID == original.ID || post.CreateAt <= original.CreateAt || len(post.FileIDs) != 1 {
			return nil, true, errReportBinding
		}
		consent = &post
	}
	if consent == nil {
		return nil, true, nil
	}
	stamp := func(id string) int64 {
		for _, post := range p.Posts {
			if post.ID == id && post.UserID == e.Bot.ID && post.DeleteAt == 0 && post.EditAt == 0 && post.ChannelID == card.Channel && post.Root() == card.Thread {
				return post.CreateAt
			}
		}
		return 0
	}
	earlier, later := stamp(prev.Report.Prior.Post), stamp(out.Post)
	if earlier <= 0 || later <= earlier {
		return nil, true, errReportBinding
	}
	if consent.CreateAt <= earlier || consent.CreateAt >= later {
		return nil, true, nil
	}
	if out.Position <= a.Position {
		return nil, true, errReportBinding
	}
	for _, session := range snap.Sessions {
		for _, r := range session.Runs {
			if r.Terminal() {
				continue
			}
			other, err := contract(session, r)
			if err != nil {
				return nil, true, err
			}
			if other.Report != nil && other.Report.Job == card.Job {
				return nil, true, errors.New("previous report work still active")
			}
		}
	}
	req := reportRequest{e: e, w: w, card: card, env: prev, run: run}
	if _, err := req.checkpointReceipt(ctx, snap, p); err != nil {
		return nil, true, err
	}
	// Verify the known anchor as a delivered checkpoint of this same signed
	// method and audience. Its digest must not come from chat text.
	if err := e.checkApprovalAnchor(ctx, w, card, prev, snap, p, a, consent.CreateAt); err != nil {
		return nil, true, err
	}
	before, after := conversation.PostVersion(original), conversation.PostVersion(*consent)
	return &reportjob.MethodRevision{
		Original: before.ID, OriginalHash: before.Hash, OriginalEdited: before.EditedAt,
		Post: after.ID, PostHash: after.Hash, File: consent.FileIDs[0],
		From: a.From, To: a.To, Approval: a.Digest(), Previous: u,
		CompletedRun: run.ID, CompletedSHA: out.SHA, CompletedPosition: out.Position,
	}, true, nil
}

func evidenceLineage(s *reportjob.Stage, prior *reportjob.MethodRevision) bool {
	return s != nil && s.Method != nil && s.Method.Match(*prior)
}

func (e *Engine) checkApprovalAnchor(ctx context.Context, w config.Workflow, card reportjob.Card, prev conversation.Envelope, snap conversation.Snapshot, p *delivery.Publisher, a reportjob.ChainedApproval, approvedAt int64) error {
	for _, s := range snap.Sessions {
		for _, r := range s.Runs {
			if r.ID != a.CheckpointRun {
				continue
			}
			if r.Status != "completed" || r.CancelRequested || r.SessionID != s.ID || s.ExternalKey != prev.Key().External() {
				return errReportBinding
			}
			source, err := protectedContract(&s, &r, w, prev.Key())
			if err != nil || !evidenceLineage(source.Report, prev.Report.Method) || !source.Report.Valid(card) ||
				source.Report.Number != a.Stage || !reportInputBound(w, source, card) ||
				source.AccessContext.Subject != prev.AccessContext.Subject || source.AccessProof.ProjectionDigest != prev.AccessProof.ProjectionDigest ||
				!slices.Equal(source.AccessProof.AudienceSubjects, prev.AccessProof.AudienceSubjects) {
				return errReportBinding
			}
			if _, err = reportAssignment(source, card, e.SourceID); err != nil {
				return err
			}
			out, artifact, err := e.reportReceipt(ctx, p, source, r)
			if err != nil {
				return err
			}
			if out == nil || artifact.Name != reportjob.CheckpointName || out.Position != a.Position || out.SHA != a.Checkpoint {
				return errReportBinding
			}
			for _, post := range p.Posts {
				if post.ID == out.Post && post.EditAt == 0 && post.CreateAt > 0 && post.CreateAt < approvedAt {
					return nil
				}
			}
			return errReportBinding
		}
	}
	return errReportBinding
}

// A frozen request may return from backoff or a process restart. Resolve the
// same choice again from the current native thread before the SDK sends it.
func (e *Engine) confirmCheckpointChoice(ctx context.Context, card reportjob.Card, p pending, snap conversation.Snapshot, native *delivery.Publisher) error {
	env := p.Envelope
	actual := env.Report.Method
	prior := env.Report.Prior
	var source *conversation.Session
	var producer *conversation.Run
	for _, session := range snap.Sessions {
		for _, run := range session.Runs {
			candidate, err := contract(session, run)
			if err != nil || candidate.Report == nil || candidate.Report.Job != card.Job {
				continue
			}
			if candidate.Report.Number >= env.Report.Number {
				return errors.New("checkpoint successor already registered")
			}
			if session.ID == prior.Session && run.ID == prior.Run {
				if source != nil || run.SessionID != session.ID || run.CancelRequested || session.ExternalKey != env.Key().External() {
					return errReportBinding
				}
				source, producer = &session, &run
			}
		}
	}
	if source == nil {
		return errReportBinding
	}
	previous, err := protectedContract(source, producer, p.Workflow, env.Key())
	if err != nil || previous.Report == nil || !previous.Report.Valid(card) || !reportInputBound(p.Workflow, previous, card) {
		return errReportBinding
	}
	oldPost, err := e.reportCommand(ctx, card, previous)
	if err != nil {
		return err
	}
	selected, _, err := e.checkpointMethod(ctx, p.Workflow, card, previous, *producer, snap, native, oldPost, *prior)
	if err != nil {
		return err
	}
	if selected == nil {
		return errReportBinding
	}
	selected.First = env.Report.Number
	if !selected.Match(*actual) {
		return errReportBinding
	}
	return nil
}

// A frozen v4 retry keeps its selected method, native archive and predecessor.
// Re-read the signed failure and current thread before dispatching the request.
func (e *Engine) confirmCheckpointRetry(ctx context.Context, card reportjob.Card, p pending, snap conversation.Snapshot, native *delivery.Publisher) error {
	env := p.Envelope
	next := env.Report
	if next.RetryRun != p.Predecessor || env.Predecessor != next.RetryRun {
		return errReportBinding
	}
	found := false
	for _, session := range snap.Sessions {
		for _, run := range session.Runs {
			candidate, err := contract(session, run)
			if err != nil || candidate.Report == nil || candidate.Report.Job != card.Job {
				continue
			}
			if next.Method != nil && next.Method.FirstStoppedRun != "" && candidate.Report.Number == next.Number &&
				(run.ID == next.Method.FirstStoppedRun || run.ID == next.Method.StoppedRun) {
				// Both old generations are revalidated together against the v5 approval.
				continue
			}
			if !run.Terminal() || candidate.Report.Number > next.Number ||
				candidate.Report.Number == next.Number && candidate.Report.Attempt >= next.Attempt {
				return errReportBinding
			}
			if run.ID != next.RetryRun {
				continue
			}
			prev, err := protectedContract(&session, &run, p.Workflow, env.Key())
			if err != nil || found || session.ExternalKey != env.Key().External() || run.SessionID != session.ID ||
				!reportInputBound(p.Workflow, prev, card) {
				return errReportBinding
			}
			switch {
			case next.ServiceStopSHA != "":
				a, err := reportAssignment(prev, card, e.SourceID)
				if err != nil {
					return err
				}
				proof, err := serviceStopEvidence(ctx, p.Workflow, card, prev, run, session.SandboxState, a)
				if err != nil || proof != next.ServiceStopSHA {
					return errReportBinding
				}
			case next.StoppedResultSHA != "":
				a, err := reportAssignment(prev, card, e.SourceID)
				if err != nil || session.SandboxState != "deleted" {
					return errReportBinding
				}
				boundary, err := stoppedUpload(ctx, card, prev, run, a)
				if err != nil {
					return err
				}
				if boundary.ResultSHA != next.StoppedResultSHA || boundary.AuditSHA != next.UploadAuditSHA || boundary.Name != next.StoredName || boundary.File != next.StoredFileID || boundary.Invocation != env.AccessContext.InvocationID.String() {
					return errReportBinding
				}
			case next.LateSourceRetry:
				if session.SandboxState != "deleted" || !lateSourceFailure(prev, run) {
					return errReportBinding
				}
			case !signedPreUploadStop(prev, run):
				return errReportBinding
			}
			old := prev.Report
			if old.Number != next.Number || old.Attempt+1 != next.Attempt || old.Storage != next.Storage ||
				(old.Method == nil) != (next.Method == nil) || old.Method != nil && !old.Method.Match(*next.Method) || old.Prior == nil || *old.Prior != *next.Prior ||
				prev.Anchor != env.Anchor || prev.AccessContext.Subject != env.AccessContext.Subject ||
				prev.AccessProof.ProjectionDigest != env.AccessProof.ProjectionDigest ||
				!slices.Equal(prev.AccessProof.AudienceSubjects, env.AccessProof.AudienceSubjects) {
				return errReportBinding
			}
			if _, err = reportAssignment(prev, card, e.SourceID); err != nil {
				return err
			}
			out, _, err := e.reportReceipt(ctx, native, prev, run)
			if err != nil {
				return err
			}
			if out != nil {
				return errReportBinding
			}
			found = true
		}
	}
	if !found {
		return errReportBinding
	}
	return nil
}
