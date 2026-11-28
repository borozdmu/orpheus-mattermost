package service

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

const dnsSubmissionLine = "Mattermost file hook failed: stage=report_submission; URLError: gaierror: errno=-3; DNS lookup failed\n"

func failBeforeDNSConnect(r *conversation.Run, token string) {
	terminalHandoffHook(r, token)
	r.Hooks[0].Output = reportSourceMarker(token, r.ID, "attempted-submission", "report-submission-v1") + dnsSubmissionLine
}

// Advance the approved revision past its first stage. Both the original
// command and its replacement, the archive and its publication are genuine
// within this synthetic Mattermost and Core.
func ordinaryDNSStage(t *testing.T) (reportTest, []byte) {
	t.Helper()
	f, a := prepareMethodTest(t)
	publishMethodResult(t, f, reportjob.CheckpointName, methodCheckpoint(t, f, 1, 24))
	addMethodPost(f, a)
	methodThread(t, f)
	s, r, token := f.stage(t)
	if code, _ := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != http.StatusOK {
		t.Fatal("the replacement method never opened the native input", code)
	}
	checkpoint := methodCheckpoint(t, f, 2, 33)
	publishMethodResult(t, f, reportjob.CheckpointName, checkpoint)
	methodThread(t, f)
	return f, checkpoint
}

func TestReportSubmissionDNSRequiresExactPreconnectEvidence(t *testing.T) {
	f, _ := ordinaryDNSStage(t)
	_, active, token := f.stage(t)
	env := f.api.attempts[len(f.api.attempts)-1].Envelope
	for _, fault := range []string{"none", "permanent-dns", "tls", "read-timeout", "reset", "http-forbidden", "generic-dns", "wrong-stage", "unrelated-line", "no-final-lf", "unsigned", "different-run", "partial", "cancelled", "nonterminal", "late-hook", "duplicate-hook", "first-stage-of-method", "retry", "diagnostic", "no-archive", "no-journal"} {
		t.Run(fault, func(t *testing.T) {
			r := active
			failBeforeDNSConnect(&r, token)
			e := env
			stage := *e.Report
			e.Report = &stage
			h := &r.Hooks[0]
			marker := reportSourceMarker(token, r.ID, "attempted-submission", "report-submission-v1")
			if len(h.Output) != 188 {
				t.Fatal("the synthetic error no longer has the complete observed shape")
			}
			switch fault {
			case "permanent-dns":
				h.Output = strings.Replace(h.Output, "errno=-3", "errno=-2", 1)
			case "tls", "read-timeout", "reset", "http-forbidden":
				h.Output = marker + "Mattermost file hook failed: stage=report_submission; " + map[string]string{"tls": "SSLError: TLS handshake failed", "read-timeout": "TimeoutError: timed out", "reset": "ConnectionResetError: connection reset", "http-forbidden": "HTTPError: HTTP 403"}[fault] + "\n"
			case "generic-dns":
				h.Output = marker + "DNS lookup failed\n"
			case "wrong-stage":
				h.Output = strings.Replace(h.Output, "stage=report_submission", "stage=report_checkpoint", 1)
			case "unrelated-line":
				h.Output += "additional work may have run\n"
			case "no-final-lf":
				h.Output = strings.TrimSuffix(h.Output, "\n")
			case "unsigned":
				h.Output = dnsSubmissionLine
			case "different-run":
				h.Output = reportSourceMarker(token, "other-run", "attempted-submission", "report-submission-v1") + dnsSubmissionLine
			case "partial":
				h.Completeness = "truncated"
			case "cancelled":
				r.CancelRequested = true
			case "nonterminal":
				r.Status = "running"
			case "late-hook":
				h.DeadlineAt = h.StartedAt
			case "duplicate-hook":
				r.Hooks = append(r.Hooks, *h)
			case "first-stage-of-method":
				stage.Number = stage.Method.First
			case "retry":
				stage.Attempt = 1
			case "diagnostic":
				stage.Diagnostic = true
			case "no-archive":
				stage.Prior = nil
			case "no-journal":
				stage.Storage = ""
			}
			if preconnectSubmissionFailure(e, r) != (fault == "none") {
				t.Fatal("unexpected DNS evidence classification", fault)
			}
		})
	}
}

func TestReportSubmissionDNSRecoversOpenedNativeCheckpointOnce(t *testing.T) {
	for _, fault := range []string{"none", "not-opened", "readers-changed", "prior-edited", "uncertain-upload", "source-revoked"} {
		t.Run(fault, func(t *testing.T) {
			f, checkpoint := ordinaryDNSStage(t)
			before := len(f.api.attempts)
			old := f.api.attempts[before-1].Envelope
			s, r, token := f.stage(t)
			if fault != "not-opened" {
				if code, data := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(data, checkpoint) {
					t.Fatal("missing positive native opening", code)
				}
			}
			result := methodCheckpoint(t, f, old.Report.Number, 34)
			switch fault {
			case "readers-changed":
				f.mm.audience = append(f.mm.audience, strings.Repeat("z", 26))
			case "prior-edited":
				i := slices.IndexFunc(f.mm.posts, func(p mattermost.Post) bool { return p.ID == old.Report.Prior.Post })
				if i < 0 {
					t.Fatal("missing old archive")
				}
				f.mm.posts[i].EditAt = f.mm.posts[i].CreateAt + 1
				f.mm.posts[i].Message += " (altered receipt)"
			case "uncertain-upload":
				f.e.MM = completedUploadWithLostResponse{f.mm}
				if code, _ := f.call(t, s.ID, r.ID, token, "result", reportjob.CheckpointName, result); code == http.StatusOK {
					t.Fatal("expected indeterminate real upload")
				}
			}
			lastIndex := len(f.api.snapshot.Sessions) - 1
			failBeforeDNSConnect(&f.api.snapshot.Sessions[lastIndex].Runs[0], token)
			up, posts := f.mm.uploads, f.mm.calls
			_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if fault != "none" && fault != "source-revoked" {
				if len(f.api.attempts) != before || f.mm.uploads != up || f.mm.calls != posts {
					t.Fatalf("%s: admissions %d→%d, uploads %d→%d, posts %d→%d", fault, before, len(f.api.attempts), up, f.mm.uploads, posts, f.mm.calls)
				}
				return
			}
			if len(f.api.attempts) != before+1 {
				t.Fatal("did not create exactly one fresh attempt", len(f.api.attempts), before)
			}
			fresh := f.api.attempts[before].Envelope
			if fresh.Report.Attempt != 1 || fresh.Report.Diagnostic || fresh.Report.Number != old.Report.Number || fresh.Report.RetryRun != r.ID || fresh.Predecessor != r.ID || *fresh.Report.Prior != *old.Report.Prior || fresh.Report.Prior.Position != 33 || fresh.Report.Prior.SHA != attachments.Hash(checkpoint) || !fresh.Report.Method.Match(*old.Report.Method) || fresh.Report.Storage != old.Report.Storage || fresh.Key() != old.Key() || fresh.Anchor != old.Anchor || fresh.AccessContext.Subject != old.AccessContext.Subject || !slices.Equal(fresh.AccessProof.AudienceSubjects, old.AccessProof.AudienceSubjects) || fresh.AccessContext.InvocationID == old.AccessContext.InvocationID {
				t.Fatal("changed the original assignment, recipient, method or prior; or reused old authority")
			}
			f.e.pending = nil
			methodThread(t, f)
			if len(f.api.attempts) != before+1 {
				t.Fatal("restart repeated the handoff")
			}
			// Mimic a request already in flight before the terminal Core snapshot.
			// Even an apparent active old generation must never publish after handoff.
			terminal := f.api.snapshot.Sessions[lastIndex].Runs[0]
			f.api.snapshot.Sessions[lastIndex].Runs[0] = r
			if code, _ := f.call(t, s.ID, r.ID, token, "result", reportjob.CheckpointName, result); code == http.StatusOK || f.mm.uploads != up || f.mm.calls != posts {
				t.Fatal("late original POST reached the external service", code)
			}
			f.api.snapshot.Sessions[lastIndex].Runs[0] = terminal
			s2, r2, token2 := f.stage(t)
			if s.ID == s2.ID || r.ID == r2.ID || token == token2 {
				t.Fatal("new attempt reused prior session or capability")
			}
			if fault == "source-revoked" {
				f.api.decision = func(string) error { return &orpheus.Error{Status: http.StatusForbidden} }
			}
			f.api.decisions = nil
			code, restored := f.call(t, s2.ID, r2.ID, token2, "checkpoint", "", nil)
			if fault == "source-revoked" {
				if code != http.StatusForbidden || bytes.Equal(restored, checkpoint) {
					t.Fatal("revoked source disclosed checkpoint")
				}
				return
			}
			if code != http.StatusOK || !bytes.Equal(checkpoint, restored) || !slices.Equal(f.api.decisions, []string{"restore", "restore"}) {
				t.Fatal("unchanged checkpoint was not restored with a current grant", code, f.api.decisions)
			}
			// This exceptional handoff is never a renewable retry allowance.
			failBeforeDNSConnect(&f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0], token2)
			_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if len(f.api.attempts) != before+1 || f.mm.uploads != up {
				t.Fatal("second DNS failure replayed the job or uploaded another artifact")
			}
		})
	}
}

func TestReportSubmissionDNSKeepsBothApprovedMethods(t *testing.T) {
	f, oldCheckpoint, _ := positionedSecondMethod(t, true)
	first := f.api.attempts[len(f.api.attempts)-1].Envelope
	approval, command := installSecondMethodFixture(t, f, *first.Report)
	methodThread(t, f)
	s, r, token := f.stage(t)
	if code, original := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(original, oldCheckpoint) {
		t.Fatal("second authorised method could not restore its original input", code)
	}
	checkpoint := methodCheckpoint(t, f, first.Report.Number, 33)
	publishMethodResult(t, f, reportjob.CheckpointName, checkpoint)
	methodThread(t, f)
	before := len(f.api.attempts)
	old := f.api.attempts[before-1].Envelope
	if old.Report.Method.Previous == nil || old.Report.Number <= old.Report.Method.First || old.Report.Method.Post != command.ID || old.Report.Method.Previous.Post != first.Report.Method.Post || old.Report.Method.Original != first.Report.Method.Post || old.Report.Method.Previous.Original != first.Report.Method.Original {
		t.Fatal("fixture did not preserve the initial command and both real method commands")
	}
	s, r, token = f.stage(t)
	if code, source := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(checkpoint, source) {
		t.Fatal("ordinary stage did not open its exact prior", code)
	}
	failBeforeDNSConnect(&f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0], token)
	methodThread(t, f)
	if len(f.api.attempts) != before+1 {
		t.Fatal("failed ordinary stage from second method was not recovered exactly once")
	}
	fresh := f.api.attempts[before].Envelope
	firstApproval, err := loadMethodApproval(f.card)
	if err != nil || !fresh.Report.ApprovedSecond(f.card, firstApproval, approval) || !fresh.Report.Method.Match(*old.Report.Method) || fresh.Report.Attempt != 1 || fresh.Report.Number != old.Report.Number || fresh.Report.RetryRun != r.ID || fresh.Predecessor != r.ID || *fresh.Report.Prior != *old.Report.Prior || fresh.Anchor != command.ID || fresh.AccessContext.InvocationID == old.AccessContext.InvocationID || fresh.Key() != old.Key() || fresh.AccessContext.Subject != old.AccessContext.Subject || !slices.Equal(fresh.AccessProof.AudienceSubjects, old.AccessProof.AudienceSubjects) {
		t.Fatal("second revision acquired a different authority, conversation, predecessor or method")
	}
	s2, r2, c2 := f.stage(t)
	if code, program := f.call(t, s2.ID, r2.ID, c2, "method", "", nil); code != http.StatusOK || string(program) != secondProgram {
		t.Fatal("handoff restored the old executable", code)
	}
	f.api.decisions = nil
	if code, data := f.call(t, s2.ID, r2.ID, c2, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(data, checkpoint) || !slices.Equal(f.api.decisions, []string{"restore", "restore"}) {
		t.Fatal("fresh stage did not restore its original sealed bytes with fresh checks", code)
	}
}
