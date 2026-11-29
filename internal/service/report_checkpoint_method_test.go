package service

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

func publishedApproval(t *testing.T) (reportTest, reportjob.ChainedApproval, mattermost.Post, []byte) {
	t.Helper()
	f, cards, _ := chainedFixture(t)
	env := f.api.attempts[len(f.api.attempts)-1].Envelope
	s, r, token := f.stage(t)
	if code, _ := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != http.StatusOK {
		t.Fatal(code)
	}
	u := env.Report.Method
	program := []byte("reviewed next program")
	ref := env.Report.Prior
	a := reportjob.ChainedApproval{Schema: reportjob.AfterCheckpointSchema, Job: f.card.Job, Card: f.card.Digest(), Previous: u.Approval, From: u.To, To: attachments.Hash(program), FileName: "next.pyz", Checkpoint: ref.SHA, Position: ref.Position, Stage: env.Report.Number - 1, CheckpointRun: ref.Run}
	cards[u.Approval] = a
	id := func() string { return strings.ReplaceAll(uuid.NewString(), "-", "")[:26] }
	file := id()
	anchor, err := f.mm.Post(t.Context(), ref.Post)
	if err != nil {
		t.Fatal(err)
	}
	post := mattermost.Post{ID: id(), UserID: f.card.Actor, ChannelID: f.card.Channel, RootID: f.card.Thread, CreateAt: anchor.CreateAt + 10, FileIDs: []string{file}, Message: a.Command(f.e.Bot.Username)}
	f.mm.posts = append(f.mm.posts, post)
	f.mm.infos[file] = mattermost.FileInfo{ID: file, PostID: post.ID, UserID: post.UserID, Name: a.FileName, Size: int64(len(program)), MIME: "application/zip"}
	f.mm.data[file] = program
	return f, a, post, program
}

func TestApprovedCheckpointChoosesExactNextArchive(t *testing.T) {
	f, _, post, program := publishedApproval(t)
	before := len(f.api.attempts)
	methodThread(t, f)
	if len(f.api.attempts) != before {
		t.Fatal("interrupted active work")
	}
	env := f.api.attempts[before-1].Envelope
	archive := methodCheckpoint(t, f, env.Report.Number, int(env.Report.Prior.Position)+2)
	publishMethodResult(t, f, reportjob.CheckpointName, archive)
	f.mm.posts[len(f.mm.posts)-1].CreateAt = post.CreateAt + 10
	methodThread(t, f)
	if len(f.api.attempts) != before+1 {
		t.Fatal("missing admission")
	}
	next := f.api.attempts[before].Envelope
	if next.Anchor != post.ID || next.Predecessor != next.Report.Prior.Run || next.Report.Method.CompletedRun != next.Predecessor || next.Report.Prior.SHA != attachments.Hash(archive) || next.Report.Number != env.Report.Number+1 {
		t.Fatal("incorrect boundary")
	}
	s, r, token := f.stage(t)
	if code, data := f.call(t, s.ID, r.ID, token, "method", "", nil); code != 200 || !bytes.Equal(data, program) {
		t.Fatal("incorrect method", code)
	}
	if code, data := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != 200 || !bytes.Equal(data, archive) {
		t.Fatal("incorrect checkpoint", code)
	}
	publishMethodResult(t, f, reportjob.WorkbookName, methodWorkbook(t))
	methodThread(t, f)
	if len(f.api.attempts) != before+1 {
		t.Fatal("replayed completed job")
	}
}

func TestApprovedCheckpointRespectsFinalAndNativeConsent(t *testing.T) {
	for _, fault := range []string{"workbook", "foreign", "late", "equal-time", "edited", "duplicate", "changed-file", "member-change", "previous-receipt-missing", "older-active", "unknown-upload"} {
		t.Run(fault, func(t *testing.T) {
			f, _, post, _ := publishedApproval(t)
			initial := len(f.api.attempts)
			env := f.api.attempts[initial-1].Envelope
			blob := methodCheckpoint(t, f, env.Report.Number, int(env.Report.Prior.Position)+2)
			switch fault {
			case "unknown-upload":
				s, r, token := f.stage(t)
				f.e.MM = completedUploadWithLostResponse{f.mm}
				if code, _ := f.call(t, s.ID, r.ID, token, "result", reportjob.CheckpointName, blob); code == 200 {
					t.Fatal("missing injected failure")
				}
				f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0].Status = "failed"
			case "workbook":
				publishMethodResult(t, f, reportjob.WorkbookName, methodWorkbook(t))
			default:
				publishMethodResult(t, f, reportjob.CheckpointName, blob)
			}
			if fault != "unknown-upload" {
				f.mm.posts[len(f.mm.posts)-1].CreateAt = post.CreateAt + 10
			}
			for i := range f.mm.posts {
				p := &f.mm.posts[i]
				if p.ID == env.Report.Prior.Post && fault == "previous-receipt-missing" {
					p.FileIDs = nil
				}
				if p.ID != post.ID {
					continue
				}
				switch fault {
				case "foreign":
					p.UserID = strings.Repeat("x", 26)
				case "late":
					p.CreateAt += 11
				case "equal-time":
					p.CreateAt += 10
				case "edited":
					p.EditAt = p.CreateAt + 1
				}
			}
			if fault == "older-active" {
				f.api.snapshot.Sessions[0].Runs[0].Status = "running"
			}
			if fault == "duplicate" {
				post.ID = strings.Repeat("9", 26)
				f.mm.posts = append(f.mm.posts, post)
			}
			if fault == "changed-file" {
				f.mm.data[post.FileIDs[0]] = []byte("wrong bytes")
			}
			if fault == "member-change" {
				f.mm.audience = append(f.mm.audience, strings.Repeat("f", 26))
			}
			_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			for _, candidate := range f.api.attempts[initial:] {
				if candidate.Envelope.Report != nil && candidate.Envelope.Report.Method.CompletedRun != "" {
					t.Fatal("changed method")
				}
			}
			if fault == "workbook" && len(f.api.attempts) != initial {
				t.Fatal("final workbook must win")
			}
		})
	}
}
func TestApprovedCheckpointLostCoreReply(t *testing.T) {
	for _, outcome := range []string{"local", "dispatched", "approval-duplicated", "checkpoint-deleted"} {
		t.Run(outcome, func(t *testing.T) {
			f, _, post, _ := publishedApproval(t)
			n := len(f.api.attempts)
			old := f.api.attempts[n-1].Envelope
			cp := methodCheckpoint(t, f, old.Report.Number, int(old.Report.Prior.Position)+2)
			publishMethodResult(t, f, reportjob.CheckpointName, cp)
			f.mm.posts[len(f.mm.posts)-1].CreateAt = post.CreateAt + 10
			f.api.failure = errors.New("local test rejection")
			if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); err == nil || len(f.api.attempts) != n+1 {
				t.Fatal("expected a locally frozen method admission", err)
			}
			next := f.api.attempts[n].Envelope
			if outcome == "dispatched" {
				j, err := openPublication(f.card)
				if err != nil {
					t.Fatal(err)
				}
				err = j.Record(t.Context(), reportjob.PublicationEvent{Stage: next.Report.Number, Run: next.Report.Method.CompletedRun, Invocation: next.AccessContext.InvocationID.String(), Digest: attachments.Hash([]byte("uncertain exact outgoing request")), Action: "method-submit"})
				_ = j.File.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			if outcome == "approval-duplicated" {
				post.ID = strings.Repeat("8", 26)
				f.mm.posts = append(f.mm.posts, post)
			}
			if outcome == "checkpoint-deleted" {
				for i := range f.mm.posts {
					if f.mm.posts[i].ID == old.Report.Prior.Post {
						f.mm.posts[i].FileIDs = nil
					}
				}
			}
			f.e.clear(f.key)
			err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if outcome == "local" {
				if err != nil || len(f.api.attempts) != n+2 {
					t.Fatal(err)
				}
				again := f.api.attempts[n+1].Envelope
				if again.AccessContext.InvocationID != next.AccessContext.InvocationID || *again.Report.Prior != *next.Report.Prior || !again.Report.Method.Match(*next.Report.Method) {
					t.Fatal("recovered a different request")
				}
			} else if len(f.api.attempts) != n+1 {
				t.Fatal("uncertain or revoked registration was submitted")
			}
		})
	}
}

func TestApprovedCheckpointFirstStageRetries(t *testing.T) {
	for _, fault := range []string{"recover", "cap", "no-open", "deny", "unsigned", "attempted", "uncertain-file", "changed-audience", "removed-checkpoint", "pre-http-restart", "uncertain-admission", "source-revoked"} {
		t.Run(fault, func(t *testing.T) {
			f, _, post, program := publishedApproval(t)
			initial := len(f.api.attempts)
			old := f.api.attempts[initial-1].Envelope
			cp := methodCheckpoint(t, f, old.Report.Number, int(old.Report.Prior.Position)+3)
			publishMethodResult(t, f, reportjob.CheckpointName, cp)
			f.mm.posts[len(f.mm.posts)-1].CreateAt = post.CreateAt + 10
			methodThread(t, f)
			first := f.api.attempts[initial].Envelope
			uploads, nativePosts := f.mm.uploads, len(f.mm.posts)
			for attempt := range 4 {
				before := len(f.api.attempts)
				env := f.api.attempts[before-1].Envelope
				s, r, token := f.stage(t)
				j, err := openPublication(f.card)
				if err != nil {
					t.Fatal(err)
				}
				// The service fixture uses a fake Core. Record the real SDK's
				// durable HTTP boundary before testing the first broker callback.
				reg := env.Predecessor
				err = j.Record(t.Context(), reportjob.PublicationEvent{Stage: env.Report.Number, Run: reg, Invocation: env.AccessContext.InvocationID.String(), Action: "method-submit", Digest: attachments.Hash([]byte("encoded admission " + reg))})
				_ = j.File.Close()
				if err != nil {
					t.Fatal(err)
				}
				if fault != "no-open" {
					f.api.decisions = nil
					if code, body := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != 200 || !bytes.Equal(body, cp) || !slices.Equal(f.api.decisions, []string{"restore", "restore"}) {
						t.Fatal("checkpoint authorization", code)
					}
				}
				if fault == "uncertain-file" {
					f.e.MM = completedUploadWithLostResponse{f.mm}
					if code, _ := f.call(t, s.ID, r.ID, token, "result", reportjob.WorkbookName, methodWorkbook(t)); code == 200 || f.mm.uploads != uploads+1 {
						t.Fatal("missing uncertain upload")
					}
				}
				last := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0]
				terminalHandoffHook(last, token)
				h := &last.Hooks[0]
				switch fault {
				case "deny":
					h.Output = "report-calculation-v1 schema_data_access_denied\n" + h.Output
				case "unsigned":
					terminalHandoffHook(last, "another stage")
				case "attempted":
					h.Output += reportSourceMarker(token, r.ID, "attempted-submission", "report-submission-v1")
				case "changed-audience":
					f.mm.audience = append(f.mm.audience, strings.Repeat("n", 26))
				case "removed-checkpoint":
					for i := range f.mm.posts {
						if f.mm.posts[i].ID == env.Report.Prior.Post {
							f.mm.posts[i].FileIDs = nil
						}
					}
				default:
					h.Output = "report-calculation-v1 sources_data_service_unavailable\n" + h.Output
				}
				lostAdmission := fault == "uncertain-admission" || fault == "pre-http-restart"
				if lostAdmission {
					f.api.failure = errors.New("injected admission failure")
				}
				_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
				if fault != "recover" && fault != "cap" && fault != "source-revoked" && !lostAdmission || attempt == 3 {
					if len(f.api.attempts) != before {
						t.Fatal("unexpected retry")
					}
					return
				}
				if len(f.api.attempts) != before+1 {
					t.Fatal("signed failure of first v4 stage did not resume", attempt)
				}
				next := f.api.attempts[before].Envelope
				if next.Report.Attempt != attempt+1 || next.Predecessor != r.ID || next.Report.RetryRun != r.ID || next.Report.Number != first.Report.Number || !next.Report.Method.Match(*first.Report.Method) || *next.Report.Prior != *first.Report.Prior || next.AccessContext.InvocationID == env.AccessContext.InvocationID || next.Report.Manifest()["method_transition"] == nil {
					t.Fatal("unbound retry")
				}
				if code, _ := f.call(t, s.ID, r.ID, token, "result", reportjob.WorkbookName, methodWorkbook(t)); code == 200 || f.mm.uploads != uploads {
					t.Fatal("earlier writer published")
				}
				if lostAdmission {
					if fault == "uncertain-admission" {
						j, err := openPublication(f.card)
						if err != nil {
							t.Fatal(err)
						}
						err = j.Record(t.Context(), reportjob.PublicationEvent{Stage: next.Report.Number, Run: r.ID, Invocation: next.AccessContext.InvocationID.String(), Action: "method-submit", Digest: attachments.Hash([]byte("actual uncertain SDK request"))})
						_ = j.File.Close()
						if err != nil {
							t.Fatal(err)
						}
					}
					f.e.clear(f.key)
					f.api.failure = nil
					for range 2 {
						_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
					}
					if fault == "uncertain-admission" {
						if len(f.api.attempts) != before+1 {
							t.Fatal("dispatched registration replayed after restart")
						}
					} else if len(f.api.attempts) != before+2 || f.api.attempts[before+1].Envelope.AccessContext.InvocationID != next.AccessContext.InvocationID {
						t.Fatal("definite pre-HTTP stop did not recover exactly once")
					}
					return
				}
				if fault == "cap" {
					continue
				}
				ns, nr, nt := f.stage(t)
				if code, body := f.call(t, ns.ID, nr.ID, nt, "method", "", nil); code != 200 || !bytes.Equal(body, program) {
					t.Fatal("retried method", code)
				}
				f.api.decisions = nil
				if fault == "source-revoked" {
					f.api.decision = func(string) error { return &orpheus.Error{Status: 403} }
				}
				code, body := f.call(t, ns.ID, nr.ID, nt, "checkpoint", "", nil)
				if fault == "source-revoked" {
					if code != 403 || bytes.Equal(body, cp) {
						t.Fatal("revocation ignored", code)
					}
					return
				}
				if code != 200 || !bytes.Equal(body, cp) || !slices.Equal(f.api.decisions, []string{"restore", "restore"}) {
					t.Fatal("fresh restore", code)
				}
				publishMethodResult(t, f, reportjob.WorkbookName, methodWorkbook(t))
				methodThread(t, f)
				if len(f.api.attempts) != before+1 || f.mm.uploads != uploads+1 || len(f.mm.posts) != nativePosts+1 {
					t.Fatal("missing or duplicate workbook")
				}
				return
			}
		})
	}
}
