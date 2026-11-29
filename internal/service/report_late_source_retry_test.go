package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

// Complete both the old method and the first stage using the fourth method.
// The resulting stage is an ordinary continuation of the same protected job.
func laterCheckpointStage(t *testing.T) (reportTest, []byte) {
	t.Helper()
	f, _, post, _ := publishedApproval(t)
	old := f.api.attempts[len(f.api.attempts)-1].Envelope.Report
	transferred := methodCheckpoint(t, f, old.Number, int(old.Prior.Position)+1)
	publishMethodResult(t, f, reportjob.CheckpointName, transferred)
	f.mm.posts[len(f.mm.posts)-1].CreateAt = post.CreateAt + 10
	methodThread(t, f)
	first := f.api.attempts[len(f.api.attempts)-1].Envelope
	s, r, cap := f.stage(t)
	if first.Report.Method.CompletedRun == "" || first.Report.Method.First != first.Report.Number {
		t.Fatal("fixture did not enter the approved method")
	}
	j, err := openPublication(f.card)
	if err != nil {
		t.Fatal(err)
	}
	err = j.Record(t.Context(), reportjob.PublicationEvent{Stage: first.Report.Number, Run: first.Predecessor,
		Invocation: first.AccessContext.InvocationID.String(), Digest: attachments.Hash([]byte("synthetic method start")), Action: "method-submit"})
	_ = j.File.Close()
	if err != nil {
		t.Fatal(err)
	}
	if code, restored := f.call(t, s.ID, r.ID, cap, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(restored, transferred) {
		t.Fatal("first method stage could not restore native checkpoint", code)
	}
	cp := methodCheckpoint(t, f, first.Report.Number, 292)
	publishMethodResult(t, f, reportjob.CheckpointName, cp)
	f.mm.posts[len(f.mm.posts)-1].CreateAt = post.CreateAt + 20
	methodThread(t, f)
	stage := f.api.attempts[len(f.api.attempts)-1].Envelope.Report
	if stage.Number != first.Report.Number+1 || stage.Prior.SHA != attachments.Hash(cp) ||
		stage.Prior.Position != 292 || stage.Attempt != 0 || stage.Diagnostic || !stage.Method.Match(*first.Report.Method) {
		t.Fatal("missing ordinary continuation from native position 292")
	}
	return f, cp
}

func lateSourceExit(r *conversation.Run) {
	failCalculationFixture(r)
	r.Error = "hook_failed"
	h := &r.Hooks[0]
	h.Error, h.ExitCode, h.Output = "hook_failed", new(1), completeSourceValidation
	h.DeadlineAt = new(h.FinishedAt.Add(-time.Second))
}

func sourceHandoffs(t *testing.T, card reportjob.Card) []reportjob.PublicationEvent {
	t.Helper()
	j, err := openPublication(card)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.File.Close() }()
	data, err := os.ReadFile(j.File.Name())
	if err != nil {
		t.Fatal(err)
	}
	_, events, ok := bytes.Cut(data, []byte("\n"))
	if !ok {
		t.Fatal("missing publication header")
	}
	var handoffs []reportjob.PublicationEvent
	for line := range bytes.Lines(events) {
		var event reportjob.PublicationEvent
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		if event.Action == "source-handoff" {
			handoffs = append(handoffs, event)
		}
	}
	return handoffs
}

func TestLateSourceRetryKeepsOneWriterAndNativeCheckpoint(t *testing.T) {
	for _, fault := range []string{"none", "source-revoked", "cancel", "no-open", "unknown-delivery", "wrong-author", "missing-receipt-file", "changed-file", "attempted", "truncated", "unknown-exit", "signal", "live-sandbox", "other-hook-error"} {
		t.Run(fault, func(t *testing.T) {
			f, cp := laterCheckpointStage(t)
			before := len(f.api.attempts)
			old := f.api.attempts[before-1].Envelope
			oldIndex := len(f.api.snapshot.Sessions) - 1
			session, oldRun, oldToken := f.stage(t)
			if fault != "no-open" {
				if code, b := f.call(t, session.ID, oldRun.ID, oldToken, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(b, cp) {
					t.Fatal("missing native open", code)
				}
			}
			if fault == "unknown-delivery" {
				f.e.MM = completedUploadWithLostResponse{f.mm}
				if code, _ := f.call(t, session.ID, oldRun.ID, oldToken, "result", reportjob.WorkbookName, methodWorkbook(t)); code == http.StatusOK {
					t.Fatal("fixture did not lose the upload response")
				}
			}
			terminal := &f.api.snapshot.Sessions[oldIndex].Runs[0]
			lateSourceExit(terminal)
			f.api.snapshot.Sessions[oldIndex].SandboxState = "deleted"
			switch fault {
			case "cancel":
				terminal.CancelRequested = true
			case "wrong-author":
				i := slices.IndexFunc(f.mm.posts, func(p mattermost.Post) bool { return p.ID == old.Anchor })
				if i < 0 {
					t.Fatal("missing original method approval")
				}
				f.mm.posts[i].UserID = f.e.Bot.ID
			case "missing-receipt-file":
				delete(f.mm.infos, old.Report.Prior.File)
			case "changed-file":
				f.mm.data[old.Report.Prior.File] = []byte("altered native checkpoint")
			case "attempted":
				terminal.Hooks[0].Output += reportSourceMarker(oldToken, oldRun.ID, "attempted-submission", "report-submission-v1")
			case "truncated":
				terminal.Hooks[0].Completeness = "truncated"
			case "live-sandbox":
				f.api.snapshot.Sessions[oldIndex].SandboxState = "running"
			case "other-hook-error":
				terminal.Hooks[0].Error = "access_denied"
			case "unknown-exit":
				terminal.Hooks[0].ExitCode = nil
			case "signal":
				terminal.Hooks[0].Signal = new(9)
			}
			uploads, posts := f.mm.uploads, f.mm.calls
			_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if fault != "none" && fault != "source-revoked" && fault != "changed-file" {
				if len(f.api.attempts) != before || f.mm.uploads != uploads || len(sourceHandoffs(t, f.card)) != 0 {
					t.Fatalf("unsafe retry: attempts %d -> %d, uploads %d -> %d", before, len(f.api.attempts), uploads, f.mm.uploads)
				}
				return
			}
			if len(f.api.attempts) != before+1 {
				t.Fatal("missing one new diagnostic admission", before, len(f.api.attempts))
			}
			child := f.api.attempts[before].Envelope
			if !child.Report.Diagnostic || !child.Report.LateSourceRetry || child.Report.MethodSubmitPredecessor() != oldRun.ID ||
				child.Report.Attempt != 1 || child.Report.Number != old.Report.Number ||
				child.Predecessor != oldRun.ID || child.Report.RetryRun != oldRun.ID || child.Report.Storage != old.Report.Storage ||
				*child.Report.Prior != *old.Report.Prior || !child.Report.Method.Match(*old.Report.Method) ||
				child.AccessContext.InvocationID == old.AccessContext.InvocationID || child.Anchor != old.Anchor ||
				child.Key() != old.Key() || child.AccessContext.Subject != old.AccessContext.Subject {
				t.Fatal("retry changed job, authority, input archive, or recipient")
			}
			f.e.clear(f.key)
			methodThread(t, f)
			if len(f.api.attempts) != before+1 {
				t.Fatal("duplicate admission after restart")
			}
			assignment := testReportAssignment(t, old)
			expected := reportjob.PublicationEvent{Action: "source-handoff", Stage: old.Report.Number, Run: oldRun.ID,
				Former: old.AccessContext.InvocationID.String(), Invocation: child.AccessContext.InvocationID.String(),
				Digest: assignment.Confirmation.Digest, PriorRun: old.Report.Prior.Run, PriorSHA: old.Report.Prior.SHA}
			if events := sourceHandoffs(t, f.card); len(events) != 1 || events[0] != expected {
				t.Fatal("missing or duplicate exact handoff", events)
			}
			failed := f.api.snapshot.Sessions[oldIndex].Runs[0]
			f.api.snapshot.Sessions[oldIndex].Runs[0] = oldRun
			f.api.snapshot.Sessions[oldIndex].SandboxState = session.SandboxState
			if code, _ := f.call(t, session.ID, oldRun.ID, oldToken, "result", reportjob.WorkbookName, methodWorkbook(t)); code == http.StatusOK || f.mm.uploads != uploads || f.mm.calls != posts {
				t.Fatal("old writer escaped fence", code)
			}
			f.api.snapshot.Sessions[oldIndex].Runs[0] = failed
			f.api.snapshot.Sessions[oldIndex].SandboxState = "deleted"
			newSession, newRun, newToken := f.stage(t)
			if oldRun.ID == newRun.ID || session.ID == newSession.ID || oldToken == newToken {
				t.Fatal("reused revoked stage identity")
			}
			if fault == "changed-file" || fault == "source-revoked" {
				if fault == "source-revoked" {
					f.api.decision = func(string) error { return &orpheus.Error{Status: http.StatusForbidden} }
				}
				if code, data := f.call(t, newSession.ID, newRun.ID, newToken, "checkpoint", "", nil); code == http.StatusOK || bytes.Equal(data, cp) || f.mm.uploads != uploads || f.mm.calls != posts {
					t.Fatal("rejected restore leaked a file", code)
				}
				return
			}
			if code, data := f.call(t, newSession.ID, newRun.ID, newToken, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(data, cp) {
				t.Fatal("new authorized attempt lost sealed archive", code)
			}
			lateSourceExit(&f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0])
			methodThread(t, f)
			if len(f.api.attempts) != before+1 || f.mm.uploads != uploads {
				t.Fatal("a second diagnostic attempt or upload occurred")
			}
		})
	}
}

func TestLateSourceRetryRestartAtHTTPBoundary(t *testing.T) {
	for _, atHTTP := range []bool{false, true} {
		name := "before-http"
		if atHTTP {
			name = "uncertain-http"
		}
		t.Run(name, func(t *testing.T) {
			f, cp := laterCheckpointStage(t)
			s, old, token := f.stage(t)
			if code, data := f.call(t, s.ID, old.ID, token, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(data, cp) {
				t.Fatal("old stage failed to open native checkpoint", code)
			}
			before := len(f.api.attempts)
			sessions := len(f.api.snapshot.Sessions)
			stopped := &f.api.snapshot.Sessions[sessions-1]
			lateSourceExit(&stopped.Runs[0])
			stopped.SandboxState = "deleted"
			f.api.failure = errors.New("synthetic loss at registration")
			err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if err == nil || len(f.api.attempts) != before+1 || len(f.api.snapshot.Sessions) != sessions {
				t.Fatal("did not freeze the writer before a confirmed Core admission", err)
			}
			first := f.api.attempts[before].Envelope
			links := sourceHandoffs(t, f.card)
			if len(links) != 1 || links[0].Invocation != first.AccessContext.InvocationID.String() ||
				links[0].PriorSHA != attachments.Hash(cp) || first.Report.MethodSubmitPredecessor() != old.ID {
				t.Fatal("registration did not select the exact writer and checkpoint")
			}
			if atHTTP {
				j, err := openPublication(f.card)
				if err != nil {
					t.Fatal(err)
				}
				err = j.Record(t.Context(), reportjob.PublicationEvent{Stage: first.Report.Number, Run: old.ID,
					Invocation: first.AccessContext.InvocationID.String(), Action: "method-submit", Digest: attachments.Hash([]byte("synthetic outgoing Core request"))})
				if closeErr := j.File.Close(); err != nil || closeErr != nil {
					t.Fatal(err, closeErr)
				}
			}
			f.e.clear(f.key)
			f.api.failure = nil
			for range 2 {
				_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
				f.e.clear(f.key)
			}
			if !slices.Equal(sourceHandoffs(t, f.card), links) {
				t.Fatal("restart changed the durable handoff")
			}
			if atHTTP {
				if len(f.api.attempts) != before+1 || len(f.api.snapshot.Sessions) != sessions {
					t.Fatal("replayed an uncertain request to Core")
				}
				return
			}
			if len(f.api.attempts) != before+2 || len(f.api.snapshot.Sessions) != sessions+1 {
				t.Fatal("pre-HTTP handoff failed to resume exactly once")
			}
			next := f.api.attempts[before+1].Envelope
			if !next.Report.LateSourceRetry || next.Predecessor != old.ID || next.AccessContext.InvocationID != first.AccessContext.InvocationID ||
				next.Anchor != first.Anchor || *next.Report.Prior != *first.Report.Prior || !next.Report.Method.Match(*first.Report.Method) {
				t.Fatal("resumption changed the method, authority or checkpoint")
			}
			ns, nr, nt := f.stage(t)
			f.api.decisions = nil
			if code, data := f.call(t, ns.ID, nr.ID, nt, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(data, cp) ||
				!slices.Equal(f.api.decisions, []string{"restore", "restore"}) {
				t.Fatal("resumed stage could not restore the sealed input under its own authority", code)
			}
		})
	}
}
