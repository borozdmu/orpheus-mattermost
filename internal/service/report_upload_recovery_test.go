package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

func transferPOST(f reportTest, session, run, token string, data []byte) (int, string) {
	req := httptest.NewRequest(http.MethodPost, reportjob.BasePath+f.card.Job+"/result", bytes.NewReader(data))
	for k, v := range map[string]string{"Authorization": "Bearer " + token, "X-Orpheus-Session": session, "X-Orpheus-Run": run, "X-Artifact-Name": reportjob.CheckpointName, "X-Artifact-SHA256": attachments.Hash(data)} {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	return w.Code, w.Header().Get(reportReasonHeader)
}

func TestSafeUploadRetryPreservesNativeFile(t *testing.T) {
	for _, fault := range []string{"upload", "publish", "revoked", "lost-upload", "lost-create", "changed-confirmed-file", "changed-result"} {
		t.Run(fault, func(t *testing.T) {
			f := reportExample(t)
			session, r, token := f.stage(t)
			data := methodCheckpoint(t, f, 1, 23)
			f.api.decision = func(p string) error {
				if p == "upload" && fault == "revoked" {
					return orpheus.ErrSourceReadDenied
				}
				if p == "upload" && fault == "upload" || p == "publish" && (fault == "publish" || fault == "changed-confirmed-file" || fault == "changed-result") {
					return orpheus.ErrSourceReadUnavailable
				}
				return nil
			}
			if fault == "lost-upload" {
				f.e.MM = completedUploadWithLostResponse{f.mm}
			}
			if fault == "lost-create" {
				f.mm.lostReply = true
			}
			code, reason := transferPOST(f, session.ID, r.ID, token, data)
			safe := reason == "upload-not-started" || reason == "upload-confirmed"
			if code == 200 {
				t.Fatal("unexpected initial success")
			}
			switch fault {
			case "upload":
				if reason != "upload-not-started" || code != 503 || f.mm.uploads != 0 {
					t.Fatal(code, reason, f.mm.uploads)
				}
			case "publish", "changed-confirmed-file", "changed-result":
				if reason != "upload-confirmed" || code != 503 || f.mm.uploads != 1 {
					t.Fatal(code, reason, f.mm.uploads)
				}
			default:
				if safe {
					t.Fatal("ambiguous or negative outcome offered retry", code, reason)
				}
			}
			if fault == "changed-confirmed-file" {
				for id, info := range f.mm.infos {
					if info.Name == reportjob.CheckpointName {
						f.mm.data[id] = bytes.Repeat([]byte{'x'}, len(data))
					}
				}
			}
			if fault == "changed-result" {
				data = methodCheckpoint(t, f, 1, 24)
			}
			f.api.decision = nil
			creates := f.mm.calls
			c2, _ := transferPOST(f, session.ID, r.ID, token, data)
			if fault == "upload" || fault == "publish" {
				if c2 != 200 || f.mm.uploads != 1 || f.mm.calls != creates+1 {
					t.Fatal(c2, f.mm.uploads, f.mm.calls)
				}
				if code, _ = transferPOST(f, session.ID, r.ID, token, data); code != 200 || f.mm.uploads != 1 || f.mm.calls != creates+1 {
					t.Fatal("duplicate delivery")
				}
			} else if c2 == 200 || f.mm.calls != creates || f.mm.uploads > 1 {
				t.Fatal("ambiguous/revoked/replaced file escaped", c2)
			}
		})
	}
}

func stoppedUploadFixture(t *testing.T, mode string) (reportTest, []byte, conversation.Run, reportjob.UploadAudit) {
	t.Helper()
	f, prior := laterCheckpointStage(t)
	s, r, token := f.stage(t)
	old := f.api.attempts[len(f.api.attempts)-1].Envelope
	a := testReportAssignment(t, old)
	if a.ReportJob == nil {
		t.Fatal("absent task authority")
	}
	if code, data := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != 200 || !bytes.Equal(data, prior) {
		t.Fatal("missing positive restore", code)
	}
	out := methodCheckpoint(t, f, old.Report.Number, int(old.Report.Prior.Position)+1)
	sha := attachments.Hash(out)
	line := "report-http-v1 result result 503\n"
	if mode == "audited" {
		req := reportRequest{e: f.e, card: f.card, env: old, run: r, assignment: a}
		for _, action := range []string{"result", "upload"} {
			if err := req.recordPublication(t.Context(), action, sha); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		f.api.decision = func(p string) error {
			if p == "publish" && mode == "confirmed" || p == "upload" && mode != "confirmed" {
				return orpheus.ErrSourceReadUnavailable
			}
			return nil
		}
		line = ""
		for turn := range 2 {
			if mode == "confirmed" && turn == 1 {
				f.mm.downloadErr = context.DeadlineExceeded
			}
			code, reason := transferPOST(f, s.ID, r.ID, token, out)
			if code != 503 || mode == "confirmed" && reason != "upload-confirmed" || mode != "confirmed" && reason != "upload-not-started" {
				t.Fatal(code, reason)
			}
			line += "report-http-v1 result " + reason + " 503\n"
		}
		f.api.decision = nil
		f.mm.downloadErr = nil
	}
	terminal := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1]
	terminal.SandboxState = "deleted"
	run := &terminal.Runs[0]
	terminalHandoffHook(run, token)
	run.Error, run.Hooks[0].Error, run.Hooks[0].ExitCode = "hook_failed", "hook_failed", new(1)
	run.Hooks[0].Output = reportSourceMarker(token, run.ID, "attempted-submission", "report-submission-v1") + line + "Mattermost file hook failed: stage=report_submission; HTTPError: HTTP 503\n"
	prev := old.Report.Prior
	first := old.Report.Method
	for first.Previous != nil {
		first = first.Previous
	}
	end := *run.FinishedAt
	doc := reportjob.UploadAudit{Schema: "orpheus.mattermost.upload-audit.v1", Job: f.card.Job, Card: f.card.Digest(), Storage: old.Report.Storage,
		Actor: f.card.Actor, Channel: f.card.Channel, Thread: f.card.Thread, Original: first.Original, ApprovalPost: old.Anchor, Method: old.Report.Method.To,
		Stage: old.Report.Number, Run: r.ID, Invocation: a.InvocationID.String(), Assignment: a.Confirmation.Digest, Binding: a.ReportJob.BindingSHA256, Result: sha,
		CheckpointPost: prev.Post, CheckpointFile: prev.File, PreviousSession: prev.Session, PreviousRun: prev.Run, Checkpoint: prev.SHA, Position: prev.Position,
		ReceiverCommit: "c042f8106224d671b45ff1890204c9974019effc", ReceiverSHA: "4594106d393eeb14997b8e7ba5e078b31ab4e5183a2d4082f8301d1651edcac8",
		Audit: strings.Repeat("b", 64), StorageProof: strings.Repeat("c", 64), FirstID: 60, LastID: 131, Events: 72, Issued: 2, Revoked: 2, RestoreAllows: 2, DistinctRestore: 2, CRMReads: 9, CRMReleases: 9,
		IssuedAt: end.Add(-50 * time.Second), RestoreFirst: end.Add(-40 * time.Second), RestoreSecond: end.Add(-37 * time.Second), FirstCRM: end.Add(-31 * time.Second), LastCRM: end.Add(-time.Second),
		Finished: end, FirstRevoke: end.Add(time.Second), LastRevoke: end.Add(2 * time.Second), Approved: end.Add(time.Minute)}
	return f, prior, *run, doc
}

func TestStoppedUploadOneAuthenticatedSuccessor(t *testing.T) {
	for _, fault := range []string{"audited", "unstarted", "unproved", "missing-post", "wrong-audit", "late-publish", "cancelled", "truncated", "extra-output", "different-readers", "revoked"} {
		t.Run(fault, func(t *testing.T) {
			mode := "audited"
			if fault == "unstarted" {
				mode = fault
			}
			f, prior, r, doc := stoppedUploadFixture(t, mode)
			n := len(f.api.attempts)
			prev := f.api.attempts[n-1].Envelope
			originalLoader := loadUploadAudit
			t.Cleanup(func() { loadUploadAudit = originalLoader })
			loadUploadAudit = func(run string) (reportjob.UploadAudit, error) {
				if run != r.ID {
					t.Fatal("wrong audit lookup")
				}
				return doc, nil
			}
			terminal := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0]
			switch fault {
			case "unproved":
				doc.LaterAllows = 1
			case "wrong-audit":
				doc.Result = attachments.Hash([]byte("unrelated result"))
			case "missing-post":
				delete(f.mm.infos, prev.Report.Prior.File)
			case "cancelled":
				terminal.CancelRequested = true
			case "truncated":
				terminal.Hooks[0].Completeness = "truncated"
			case "extra-output":
				terminal.Hooks[0].Output += "trailing output\n"
			case "different-readers":
				f.mm.audience = append(f.mm.audience, strings.Repeat("z", 26))
			case "late-publish":
				req := reportRequest{e: f.e, card: f.card, env: prev, run: r, assignment: testReportAssignment(t, prev)}
				if err := req.recordPublication(t.Context(), "publish", doc.Result); err != nil {
					t.Fatal(err)
				}
			}
			_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if fault != "audited" && fault != "unstarted" && fault != "revoked" {
				if len(f.api.attempts) != n {
					t.Fatal("unexpected successor", fault)
				}
				return
			}
			if len(f.api.attempts) != n+1 {
				t.Fatal("missing one successor", fault)
			}
			child := f.api.attempts[n].Envelope
			if child.Report.StoppedResultSHA != doc.Result || child.Report.RetryRun != r.ID || child.Report.Attempt != 1 || !child.Report.Diagnostic || *child.Report.Prior != *prev.Report.Prior || child.Anchor != prev.Anchor || !child.Report.Method.Match(*prev.Report.Method) {
				t.Fatal("lost original admission")
			}
			f.e.clear(f.key)
			methodThread(t, f)
			if len(f.api.attempts) != n+1 {
				t.Fatal("duplicated admission")
			}
			s, run, token := f.stage(t)
			if fault == "revoked" {
				f.api.decision = func(string) error { return orpheus.ErrSourceReadDenied }
			}
			code, b := f.call(t, s.ID, run.ID, token, "checkpoint", "", nil)
			if fault == "revoked" {
				if code == 200 || bytes.Equal(b, prior) {
					t.Fatal("revoked source disclosed")
				}
				return
			}
			if code != 200 || !bytes.Equal(b, prior) {
				t.Fatal("native input not restored")
			}
			out := methodCheckpoint(t, f, child.Report.Number, int(child.Report.Prior.Position)+1)
			before := f.mm.uploads
			if code, _ = transferPOST(f, s.ID, run.ID, token, out); code != 200 || f.mm.uploads != before+1 {
				t.Fatal("new archive not published", code)
			}
			if code, _ = transferPOST(f, s.ID, run.ID, token, out); code != 200 || f.mm.uploads != before+1 {
				t.Fatal("duplicate file")
			}
		})
	}
}

func TestConfirmedFileContinuesWithoutSecondUpload(t *testing.T) {
	for _, fault := range []string{"none", "changed-file", "changed-bytes", "revoked", "late-create"} {
		t.Run(fault, func(t *testing.T) {
			f, _, old, doc := stoppedUploadFixture(t, "confirmed")
			n, uploads := len(f.api.attempts), f.mm.uploads
			oldEnv := f.api.attempts[n-1].Envelope
			if fault == "late-create" {
				req := reportRequest{e: f.e, card: f.card, env: oldEnv, run: old, assignment: testReportAssignment(t, oldEnv)}
				for _, action := range []string{"publish-check", "publish"} {
					if err := req.recordPublication(t.Context(), action, doc.Result); err != nil {
						t.Fatal(err)
					}
				}
			}
			_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if fault == "late-create" {
				if len(f.api.attempts) != n || f.mm.uploads != uploads {
					t.Fatal("uncertain publication retried")
				}
				return
			}
			if len(f.api.attempts) != n+1 {
				t.Fatal("missing delivery-only successor")
			}
			child := f.api.attempts[n].Envelope
			if child.Report.StoredName != reportjob.CheckpointName || child.Report.StoppedResultSHA != doc.Result {
				t.Fatal("lost confirmed file")
			}
			s, r, cap := f.stage(t)
			var file string
			for id, info := range f.mm.infos {
				if info.Name == reportjob.CheckpointName && info.PostID == "" {
					file = id
				}
			}
			if file == "" {
				t.Fatal("missing original unattached file")
			}
			switch fault {
			case "changed-file":
				info := f.mm.infos[file]
				info.UserID = f.card.Actor
				f.mm.infos[file] = info
			case "changed-bytes":
				f.mm.data[file][len(f.mm.data[file])-1] ^= 1
			case "revoked":
				f.api.decision = func(string) error { return orpheus.ErrSourceReadDenied }
			}
			code, data := f.call(t, s.ID, r.ID, cap, "stored-result", "", nil)
			if fault != "none" {
				if code == 200 || bytes.Equal(data, f.mm.data[file]) || f.mm.uploads != uploads {
					t.Fatal("unverified carried file used")
				}
				return
			}
			if code != 200 || attachments.Hash(data) != doc.Result {
				t.Fatal("missing original native bytes", code)
			}
			if code, _ = transferPOST(f, s.ID, r.ID, cap, data); code != 200 || f.mm.uploads != uploads {
				t.Fatal("confirmed file uploaded twice", code)
			}
			info := f.mm.infos[file]
			if info.PostID == "" {
				t.Fatal("original file not attached")
			}
			if code, _ = transferPOST(f, s.ID, r.ID, cap, data); code != 200 || f.mm.uploads != uploads || f.mm.infos[file].PostID != info.PostID {
				t.Fatal("duplicate native post")
			}
			active := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0]
			active.Status = "completed"
			methodThread(t, f)
			next := f.api.attempts[len(f.api.attempts)-1].Envelope.Report
			if next.Number != child.Report.Number+1 || next.Prior.Run != r.ID || next.Prior.File != file || next.Prior.Producer != old.ID || next.Manifest()["previous_run"] != old.ID {
				t.Fatal("producer and delivery receipt do not survive continuation")
			}
			ns, nr, nt := f.stage(t)
			if code, b := f.call(t, ns.ID, nr.ID, nt, "checkpoint", "", nil); code != 200 || !bytes.Equal(b, data) {
				t.Fatal("next stage lost original checkpoint", code)
			}
		})
	}
}

func TestUploadHandoffRestart(t *testing.T) {
	for _, mode := range []string{"before-http", "unknown-http"} {
		t.Run(mode, func(t *testing.T) {
			f, _, r, _ := stoppedUploadFixture(t, "unstarted")
			n, sessions := len(f.api.attempts), len(f.api.snapshot.Sessions)
			f.api.failure = errors.New("simulated interrupted submission")
			_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if len(f.api.attempts) != n+1 || len(f.api.snapshot.Sessions) != sessions {
				t.Fatal("missing persisted handoff")
			}
			first := f.api.attempts[n].Envelope
			if mode == "unknown-http" {
				j, err := openPublication(f.card)
				if err != nil {
					t.Fatal(err)
				}
				err = j.Record(t.Context(), reportjob.PublicationEvent{Stage: first.Report.Number, Run: r.ID, Invocation: first.AccessContext.InvocationID.String(), Action: "method-submit", Digest: attachments.Hash([]byte("same HTTP request"))})
				_ = j.File.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			f.e.clear(f.key)
			f.api.failure = nil
			for range 2 {
				_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
				f.e.clear(f.key)
			}
			if mode == "unknown-http" {
				if len(f.api.attempts) != n+1 || len(f.api.snapshot.Sessions) != sessions {
					t.Fatal("repeated ambiguous HTTP")
				}
				return
			}
			if len(f.api.snapshot.Sessions) != sessions+1 || len(f.api.attempts) != n+2 || f.api.attempts[n+1].Envelope.AccessContext.InvocationID != first.AccessContext.InvocationID {
				t.Fatal("lost pre-HTTP handoff")
			}
		})
	}
}
