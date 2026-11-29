package service

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

func TestCatalogDiagnosticAfterSignedTemporaryStop(t *testing.T) {
	for _, fault := range []string{"none", "absent-first-opening", "absent-second-opening", "wrong-first-signature", "first-attempted",
		"incorrect-current-method", "wrong-link", "changed-checkpoint", "different-owner", "changed-roster", "later-typed-deny", "later-unclassified", "uncertain-result", "first-finished-late"} {
		t.Run(fault, func(t *testing.T) {
			f, checkpoint := reportSourceFailure(t)
			env := f.api.attempts[len(f.api.attempts)-1].Envelope
			pin := legacyCatalogMethod
			legacyCatalogMethod = env.Report.Method.To
			t.Cleanup(func() { legacyCatalogMethod = pin })
			index := len(f.api.snapshot.Sessions) - 1
			first := &f.api.snapshot.Sessions[index].Runs[0]
			first.Status = "running"
			sid, r, cap := f.stage(t)
			if fault != "absent-first-opening" {
				if code, _ := f.call(t, sid.ID, r.ID, cap, "checkpoint", "", nil); code != http.StatusOK {
					t.Fatal("original opening", code)
				}
			}
			failCalculationFixture(first)
			end := time.Now().Add(-8 * time.Minute)
			first.FinishedAt = &end
			h := &first.Hooks[0]
			h.StartedAt = new(end.Add(-time.Minute))
			h.FinishedAt = &end
			h.DeadlineAt = new(end.Add(time.Minute))
			firstLine := reportSourceMarker(cap, first.ID, "retry-before-upload", "report-retry-v1")
			const tail = "Mattermost file hook failed: stage=report_calculation; validation failed: report calculation did not finish this stage\n"
			h.Output = firstLine + tail
			methodThread(t, f)
			if len(f.api.snapshot.Sessions) != index+2 {
				t.Fatal("first signed stop did not start the existing ordinary retry")
			}
			second := &f.api.snapshot.Sessions[index+1].Runs[0]
			sid, r, cap = f.stage(t)
			if fault != "absent-second-opening" {
				if code, _ := f.call(t, sid.ID, r.ID, cap, "checkpoint", "", nil); code != http.StatusOK {
					t.Fatal("retry opening", code)
				}
			}
			if fault == "uncertain-result" {
				f.e.MM = completedUploadWithLostResponse{f.mm}
				if code, _ := f.call(t, sid.ID, r.ID, cap, "result", reportjob.WorkbookName, methodWorkbook(t)); code == http.StatusOK {
					t.Fatal("expected uncertain upload")
				}
			}
			failCalculationFixture(second)
			second.Hooks[0].Output = completeSourceValidation
			first = &f.api.snapshot.Sessions[index].Runs[0]
			switch fault {
			case "wrong-first-signature":
				first.Hooks[0].Output = "report-retry-v1 " + strings.Repeat("a", 64) + "\n" + tail
			case "first-attempted":
				first.Hooks[0].Output += reportSourceMarker(cap, first.ID, "attempted-submission", "report-submission-v1")
			case "incorrect-current-method":
				legacyCatalogMethod = pin
			case "first-finished-late":
				first.FinishedAt = second.FinishedAt
			case "wrong-link":
				s := &f.api.snapshot.Sessions[index+1]
				raw, err := conversation.Decode(s.Messages[0].Metadata)
				if err != nil {
					t.Fatal(err)
				}
				raw.Predecessor = raw.Report.Prior.Run
				s.Messages[0].Metadata = testMetadata(raw)
			case "changed-checkpoint", "different-owner":
				for i := range f.mm.posts {
					if f.mm.posts[i].ID == env.Report.Prior.Post {
						if fault == "different-owner" {
							f.mm.posts[i].UserID = f.card.Actor
						} else {
							f.mm.posts[i].FileIDs = nil
						}
					}
				}
			case "changed-roster":
				f.mm.audience = append(f.mm.audience, strings.Repeat("z", 26))
			case "later-typed-deny":
				second.Hooks[0].Output = "report-calculation-v1 sources_data_access_denied\n" + tail
			case "later-unclassified":
				second.Hooks[0].Output = "report-calculation-v1 reviewed_source_validation\n" + tail
			}
			priorAttempts := len(f.api.attempts)
			_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if fault != "none" {
				if len(f.api.attempts) != priorAttempts {
					t.Fatal("unproven/uncertain stop resumed", fault)
				}
				return
			}
			if len(f.api.attempts) != priorAttempts+1 {
				t.Fatal("documented chain failed to resume")
			}
			fresh := f.api.attempts[priorAttempts].Envelope
			if *fresh.Report.Prior != *env.Report.Prior || fresh.Report.Attempt != 2 || fresh.Predecessor != r.ID ||
				fresh.Report.RetryRun != r.ID || fresh.AccessContext.InvocationID == env.AccessContext.InvocationID || !fresh.Report.Method.Match(*env.Report.Method) {
				t.Fatal("wrong new admission")
			}
			sid, r, cap = f.stage(t)
			f.api.decisions = nil
			code, data := f.call(t, sid.ID, r.ID, cap, "checkpoint", "", nil)
			if code != http.StatusOK || !bytes.Equal(data, checkpoint) || !slices.Equal(f.api.decisions, []string{"restore", "restore"}) {
				t.Fatal("missed checkpoint authorization")
			}
			next := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0]
			failCalculationFixture(next)
			next.Hooks[0].Output = completeSourceValidation
			methodThread(t, f)
			if len(f.api.attempts) != priorAttempts+1 {
				t.Fatal("second generic failure granted another retry")
			}
		})
	}
}
