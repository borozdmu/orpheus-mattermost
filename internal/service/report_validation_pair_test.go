package service

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

func pairJournal(t *testing.T, f reportTest, change reportjob.PublicationEvent) {
	t.Helper()
	j, err := openPublication(f.card)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.File.Close() }()
	if err = j.Record(t.Context(), change); err != nil {
		t.Fatal(err)
	}
}

func pairFixture(t *testing.T, missingDispatch bool) (reportTest, reportjob.ChainedApproval, []byte) {
	t.Helper()
	f, checkpoint := laterCheckpointStage(t)
	return appendValidationPair(t, f, checkpoint, []byte("reviewed synthetic calendar boundary"), missingDispatch)
}

func appendValidationPair(t *testing.T, f reportTest, checkpoint, next []byte, missingDispatch bool) (reportTest, reportjob.ChainedApproval, []byte) {
	t.Helper()
	var runs []string
	for i := range 2 {
		p := f.api.attempts[len(f.api.attempts)-1]
		a := testReportAssignment(t, p.Envelope)
		if !missingDispatch || i == 0 {
			pairJournal(t, f, reportjob.PublicationEvent{Action: "job-submit", Stage: p.Envelope.Report.Number, Run: p.Predecessor,
				Invocation: a.InvocationID.String(), Former: a.ReportJob.PreviousInvocationID.String(), Digest: a.ReportJob.BindingSHA256,
				Connector: a.Delivery.Connector, Source: a.Delivery.Source})
		}
		s, r, token := f.stage(t)
		runs = append(runs, r.ID)
		if code, restored := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != 200 || !bytes.Equal(restored, checkpoint) {
			t.Fatal("restore", i, code)
		}
		session := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1]
		session.SandboxState = "deleted"
		rp := &session.Runs[0]
		lateSourceExit(rp)
		finish := time.Now().Add(-time.Duration(20-5*i) * time.Minute)
		rp.FinishedAt = &finish
		h := &rp.Hooks[0]
		h.StartedAt, h.FinishedAt, h.DeadlineAt = new(finish.Add(-time.Minute)), &finish, new(finish.Add(time.Minute))
		before := len(f.api.attempts)
		methodThread(t, f)
		if i == 0 && len(f.api.attempts) != before+1 || i == 1 && len(f.api.attempts) != before {
			t.Fatal("unanticipated retry", i)
		}
	}
	p := f.api.attempts[len(f.api.attempts)-1]
	s := p.Envelope.Report
	approval := reportjob.ChainedApproval{Schema: reportjob.ValidationPairSchema,
		Job: f.card.Job, Card: f.card.Digest(), Previous: s.Method.Approval, From: s.Method.To, To: attachments.Hash(next),
		FileName: "bounded.pyz", Position: s.Prior.Position, Stage: s.Number, Checkpoint: s.Prior.SHA,
		StoppedRun: runs[1], FirstStoppedRun: runs[0], CheckpointRun: s.Prior.Run, Failure: "source_validation"}
	old := loadChainedApproval
	loadChainedApproval = func(c reportjob.Card, u *reportjob.MethodRevision) (reportjob.ChainedApproval, error) {
		if u.Approval == approval.Previous {
			return approval, nil
		}
		return old(c, u)
	}
	t.Cleanup(func() { loadChainedApproval = old })
	id := func() string { return strings.ReplaceAll(uuid.NewString(), "-", "")[:26] }
	created := time.Now().UnixMilli()
	for _, previous := range f.mm.posts {
		created = max(created, previous.CreateAt+1)
	}
	post := mattermost.Post{ID: id(), RootID: f.card.Thread, UserID: f.card.Actor, ChannelID: f.card.Channel,
		Message: approval.Command(f.e.Bot.Username), CreateAt: created, FileIDs: []string{id()}}
	f.mm.posts = append(f.mm.posts, post)
	file := post.FileIDs[0]
	f.mm.data[file] = next
	f.mm.infos[file] = mattermost.FileInfo{ID: file, PostID: post.ID, UserID: post.UserID, Name: approval.FileName, Size: int64(len(next)), MIME: "application/zip"}
	return f, approval, checkpoint
}

func TestValidationPairMethodReplacement(t *testing.T) {
	f, a, archive := pairFixture(t, false)
	start := len(f.api.attempts)
	// Fail before the SDK's request editor and discard the in-memory admission.
	f.api.failure = errors.New("synthetic interrupted before dispatch")
	if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); err == nil {
		t.Fatal("missing injected failure")
	}
	if len(f.api.attempts) != start+1 {
		t.Fatal("method did not reach submission", len(f.api.attempts), start)
	}
	wanted := f.api.attempts[start].Envelope.AccessContext.InvocationID
	f.e.clear(f.key)
	methodThread(t, f)
	p := f.api.attempts[len(f.api.attempts)-1]
	if len(f.api.attempts) != start+2 || p.Envelope.AccessContext.InvocationID != wanted || p.Predecessor != a.StoppedRun ||
		p.Envelope.Report.Method.To != a.To || p.Envelope.Report.Attempt != 0 || p.Envelope.Report.Diagnostic || p.Envelope.Report.Prior.SHA != a.Checkpoint {
		t.Fatal("new native assignment changed")
	}
	future := a
	future.Previous, future.From, future.To, future.Stage = p.Envelope.Report.Method.Approval, a.To, attachments.Hash([]byte("sixth method")), a.Stage+1
	if future.Valid(f.card, p.Envelope.Report.Method) {
		t.Fatal("v5 reused the earlier checkpoint and runs")
	}
	stage, run, token := f.stage(t)
	if code, got := f.call(t, stage.ID, run.ID, token, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(got, archive) {
		t.Fatal("changed starting archive", code)
	}
	if code, got := f.call(t, stage.ID, run.ID, token, "method", "", nil); code != 200 || attachments.Hash(got) != a.To {
		t.Fatal("changed program", code)
	}
	before := f.mm.uploads
	publishMethodResult(t, f, reportjob.CheckpointName, methodCheckpoint(t, f, a.Stage, int(a.Position)+1))
	methodThread(t, f)
	next := f.api.attempts[len(f.api.attempts)-1].Envelope
	if f.mm.uploads != before+1 || next.Report.Number != a.Stage+1 || next.Report.Prior.Run != run.ID {
		t.Fatal("missing single native successor")
	}
}

func TestValidationPairMayFollowFirstSuccessfulV5Stage(t *testing.T) {
	f, first, _ := pairFixture(t, false)
	methodThread(t, f)
	current := f.api.attempts[len(f.api.attempts)-1].Envelope
	prior := current.Report.Method
	if prior.FirstStoppedRun != first.FirstStoppedRun {
		t.Fatal("first proposed change was not registered")
	}
	s, r, token := f.stage(t)
	if code, _ := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != 200 {
		t.Fatal("first change failed to restore", code)
	}
	nextCheckpoint := methodCheckpoint(t, f, first.Stage, int(first.Position)+1)
	publishMethodResult(t, f, reportjob.CheckpointName, nextCheckpoint)
	methodThread(t, f)
	f, second, _ := appendValidationPair(t, f, nextCheckpoint, []byte("separately approved next program"), false)
	if !second.Valid(f.card, prior) || second.Position != first.Position+1 || second.Stage != first.Stage+1 || second.CheckpointRun != r.ID {
		t.Fatal("later pair lacked the native checkpoint of the preceding program")
	}
	for _, old := range []string{first.FirstStoppedRun, first.StoppedRun, first.CheckpointRun} {
		for field := range 3 {
			bad := second
			switch field {
			case 0:
				bad.FirstStoppedRun = old
			case 1:
				bad.StoppedRun = old
			default:
				bad.CheckpointRun = old
			}
			if bad.Valid(f.card, prior) {
				t.Fatal("previously used run accepted", field)
			}
		}
	}
	for _, change := range []func(*reportjob.ChainedApproval){
		func(a *reportjob.ChainedApproval) { a.Position = first.Position },
		func(a *reportjob.ChainedApproval) { a.Position = first.Position - 1 },
		func(a *reportjob.ChainedApproval) { a.Stage = first.Stage },
		func(a *reportjob.ChainedApproval) { a.Stage = first.Stage - 1 },
		func(a *reportjob.ChainedApproval) { a.To = first.From },
		func(a *reportjob.ChainedApproval) { a.To = first.To },
	} {
		bad := second
		change(&bad)
		if bad.Valid(f.card, prior) {
			t.Fatal("stale or cyclic proposal accepted")
		}
	}
	before := len(f.api.attempts)
	methodThread(t, f)
	newest := f.api.attempts[len(f.api.attempts)-1].Envelope
	if len(f.api.attempts) != before+1 || newest.Report.Method.To != second.To || !newest.Report.Method.Previous.Match(*prior) || newest.Predecessor != second.StoppedRun {
		t.Fatal("second approved method did not register")
	}
	s, r, token = f.stage(t)
	if code, data := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != 200 || !bytes.Equal(data, nextCheckpoint) {
		t.Fatal("wrong second checkpoint", code)
	}
	if code, data := f.call(t, s.ID, r.ID, token, "method", "", nil); code != 200 || attachments.Hash(data) != second.To {
		t.Fatal("wrong second program", code)
	}
	publishMethodResult(t, f, reportjob.WorkbookName, methodWorkbook(t))
	before = len(f.api.attempts)
	methodThread(t, f)
	if len(f.api.attempts) != before {
		t.Fatal("completed workbook started another writer")
	}
}

func TestValidationPairRejectsUnconfirmedReplacement(t *testing.T) {
	for _, fault := range []string{"partial", "cancel", "sibling", "pending-output", "archive", "authority", "old-post", "edited-file", "missing-dispatch", "uncertain-child", "missing-attempt", "active-old-run", "uncertain-method-submit"} {
		t.Run(fault, func(t *testing.T) {
			f, a, _ := pairFixture(t, fault == "missing-dispatch")
			before := len(f.api.attempts)
			n := len(f.api.snapshot.Sessions)
			first, last := &f.api.snapshot.Sessions[n-2], &f.api.snapshot.Sessions[n-1]
			p := f.api.attempts[before-1].Envelope
			grant := testReportAssignment(t, p)
			post := &f.mm.posts[len(f.mm.posts)-1]
			switch fault {
			case "partial":
				first.Runs[0].Hooks[0].Completeness = "truncated"
			case "cancel":
				last.Runs[0].CancelRequested = true
			case "sibling":
				f.api.snapshot.Sessions = append(f.api.snapshot.Sessions, *first)
			case "pending-output":
				pairJournal(t, f, reportjob.PublicationEvent{Action: "result", Stage: a.Stage, Run: a.StoppedRun, Invocation: grant.InvocationID.String(), Digest: attachments.Hash([]byte("raced result"))})
			case "archive":
				for i := range f.mm.posts {
					if f.mm.posts[i].ID == p.Report.Prior.Post {
						f.mm.posts[i].DeleteAt = 1
					}
				}
			case "authority":
				f.mm.audience = slices.Delete(slices.Clone(f.mm.audience), 0, 1)
			case "old-post":
				post.CreateAt = last.Runs[0].FinishedAt.UnixMilli()
			case "edited-file":
				f.mm.data[post.FileIDs[0]] = []byte("unreviewed")
			case "uncertain-child":
				pairJournal(t, f, reportjob.PublicationEvent{Action: "job-submit", Stage: a.Stage, Run: a.StoppedRun, Invocation: uuid.NewString(), Former: grant.InvocationID.String(), Digest: grant.ReportJob.BindingSHA256, Connector: grant.Delivery.Connector, Source: grant.Delivery.Source})
			case "active-old-run":
				f.api.snapshot.Sessions[n-3].Runs[0].Status = "running"
			case "missing-attempt":
				f.api.snapshot.Sessions = slices.Delete(f.api.snapshot.Sessions, n-2, n-1)
			case "uncertain-method-submit":
				f.api.failure = errors.New("unknown core outcome")
				if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); err == nil || len(f.api.attempts) != before+1 {
					t.Fatal("expected unacknowledged request")
				}
				candidate := f.api.attempts[before].Envelope
				pairJournal(t, f, reportjob.PublicationEvent{Stage: a.Stage, Run: a.StoppedRun, Invocation: candidate.AccessContext.InvocationID.String(), Action: "method-submit", Digest: attachments.Hash([]byte("encoded request"))})
				f.e.clear(f.key)
				before++
			}
			uploads := f.mm.uploads
			_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if len(f.api.attempts) != before || f.mm.uploads != uploads {
				t.Fatal("unsafe change accepted", fault)
			}
		})
	}
}

func TestValidationPairNewWriterOneSignedRetry(t *testing.T) {
	for _, mode := range []string{"one-retry", "success", "unsigned", "denial", "cancel", "uncertain-upload", "changed-readers", "no-dispatch", "duplicate-consent", "fenced-old-writer"} {
		t.Run(mode, func(t *testing.T) {
			f, a, archive := pairFixture(t, false)
			base := len(f.api.attempts)
			methodThread(t, f)
			if len(f.api.attempts) != base+1 {
				t.Fatal("new method missing")
			}
			for attempt := range 2 {
				p := f.api.attempts[len(f.api.attempts)-1]
				env := p.Envelope
				grant := testReportAssignment(t, env)
				pairJournal(t, f, reportjob.PublicationEvent{Stage: a.Stage, Run: env.Predecessor, Invocation: grant.InvocationID.String(), Action: "method-submit", Digest: attachments.Hash([]byte("encoded request " + env.Predecessor))})
				if mode != "no-dispatch" {
					pairJournal(t, f, reportjob.PublicationEvent{Stage: a.Stage, Run: env.Predecessor, Invocation: grant.InvocationID.String(), Former: grant.ReportJob.PreviousInvocationID.String(), Digest: grant.ReportJob.BindingSHA256, Action: "job-submit", Connector: grant.Delivery.Connector, Source: grant.Delivery.Source})
				}
				s, r, token := f.stage(t)
				if code, body := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != 200 || !bytes.Equal(body, archive) {
					t.Fatal("archive", code)
				}
				if attempt == 1 && mode == "success" {
					n := f.mm.uploads
					publishMethodResult(t, f, reportjob.CheckpointName, methodCheckpoint(t, f, a.Stage, int(a.Position)+1))
					methodThread(t, f)
					next := f.api.attempts[len(f.api.attempts)-1].Envelope
					if next.Report.Number != a.Stage+1 || f.mm.uploads != n+1 {
						t.Fatal("missing next native receipt")
					}
					return
				}
				last := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0]
				if mode == "uncertain-upload" {
					f.e.MM = completedUploadWithLostResponse{f.mm}
					if code, _ := f.call(t, s.ID, r.ID, token, "result", reportjob.WorkbookName, methodWorkbook(t)); code == 200 {
						t.Fatal("missing lost reply")
					}
				}
				terminalHandoffHook(last, token)
				switch mode {
				case "unsigned":
					terminalHandoffHook(last, "wrong proof")
				case "denial":
					last.Hooks[0].Output = "report-calculation-v1 sources_data_access_denied\n" + last.Hooks[0].Output
				case "cancel":
					last.CancelRequested = true
				case "changed-readers":
					f.mm.audience = slices.Delete(slices.Clone(f.mm.audience), 0, 1)
				case "duplicate-consent":
					for _, post := range f.mm.posts {
						if post.Message == a.Command(f.e.Bot.Username) {
							post.ID = "uuuuuuuuuuuuuuuuuuuuuuuuuu"
							f.mm.posts = append(f.mm.posts, post)
							break
						}
					}
				}
				before := len(f.api.attempts)
				_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
				if attempt == 1 || mode != "one-retry" && mode != "success" && mode != "fenced-old-writer" {
					if len(f.api.attempts) != before {
						t.Fatal("unsafe retry", mode, attempt)
					}
					return
				}
				if len(f.api.attempts) != before+1 {
					t.Fatal("signed temporary stop held", mode, attempt)
				}
				child := f.api.attempts[before].Envelope
				if child.Report.Attempt != 1 || child.Report.Diagnostic || child.Report.RetryRun != r.ID || child.Report.Prior.SHA != a.Checkpoint ||
					child.Report.Method.FirstStoppedRun != a.FirstStoppedRun || child.Predecessor != r.ID {
					t.Fatal("changed retry identity")
				}
				if mode == "fenced-old-writer" {
					j, err := openPublication(f.card)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = j.File.Close() }()
					err = j.Record(t.Context(), reportjob.PublicationEvent{Stage: a.Stage, Run: r.ID, Invocation: grant.InvocationID.String(), Action: "result", Digest: attachments.Hash([]byte("late result"))})
					if err == nil {
						t.Fatal("old writer accepted")
					}
					return
				}
			}
		})
	}
}
