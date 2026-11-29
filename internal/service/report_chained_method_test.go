package service

import (
	"bytes"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

func chainedFixture(t *testing.T) (reportTest, map[string]reportjob.ChainedApproval, []byte) {
	t.Helper()
	f, _, _ := positionedSecondMethod(t, true)
	old := f.api.attempts[len(f.api.attempts)-1].Envelope.Report
	installSecondMethodFixture(t, f, *old)
	methodThread(t, f)
	s, r, token := f.stage(t)
	if code, _ := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != http.StatusOK {
		t.Fatal("initial native checkpoint", code)
	}
	cp := methodCheckpoint(t, f, old.Number, 33)
	publishMethodResult(t, f, reportjob.CheckpointName, cp)
	methodThread(t, f)
	cards := map[string]reportjob.ChainedApproval{}
	load := loadChainedApproval
	loadChainedApproval = func(card reportjob.Card, previous *reportjob.MethodRevision) (reportjob.ChainedApproval, error) {
		a, ok := cards[previous.Approval]
		if !ok {
			return a, os.ErrNotExist
		}
		if !a.Valid(card, previous) {
			return a, errReportBinding
		}
		return a, nil
	}
	t.Cleanup(func() { loadChainedApproval = load })
	return f, cards, cp
}

func chainedProposal(t *testing.T, f reportTest, cards map[string]reportjob.ChainedApproval, program []byte, failure string) (reportjob.ChainedApproval, mattermost.Post) {
	t.Helper()
	env := f.api.attempts[len(f.api.attempts)-1].Envelope
	s, r, token := f.stage(t)
	if code, _ := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != http.StatusOK {
		t.Fatal("open current writer", code)
	}
	last := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0]
	failCalculationFixture(last)
	last.Hooks[0].Output = strings.Replace(markerSizeStop, "marker_size_rejected", failure, 1)
	u := env.Report.Method
	a := reportjob.ChainedApproval{
		Schema: "orpheus.mattermost.method-approval.v3", Job: f.card.Job, Card: f.card.Digest(),
		Previous: u.Approval, From: u.To, To: attachments.Hash(program), Checkpoint: env.Report.Prior.SHA,
		Position: env.Report.Prior.Position, Stage: env.Report.Number, FileName: "reviewed.pyz", StoppedRun: r.ID, Failure: failure}
	cards[u.Approval] = a
	old, err := f.mm.Post(t.Context(), u.Post)
	if err != nil {
		t.Fatal(err)
	}
	id := func() string { return strings.ReplaceAll(uuid.NewString(), "-", "")[:26] }
	file := id()
	post := mattermost.Post{ID: id(), UserID: f.card.Actor, ChannelID: f.card.Channel, RootID: f.key.Root,
		CreateAt: old.CreateAt + 5, FileIDs: []string{file}, Message: a.Command(f.e.Bot.Username)}
	f.mm.posts = append(f.mm.posts, post)
	f.mm.infos[file] = mattermost.FileInfo{ID: file, PostID: post.ID, UserID: post.UserID, Name: a.FileName, Size: int64(len(program)), MIME: "application/zip"}
	f.mm.data[file] = program
	return a, post
}

func TestChainedMethodsRestoreOnlyNativePredecessors(t *testing.T) {
	f, cards, checkpoint := chainedFixture(t)
	// The third program's ordinary stage lost DNS, handed off its journal
	// writer, then failed semantically on that new writer.
	s, r, token := f.stage(t)
	if code, _ := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != http.StatusOK {
		t.Fatal(code)
	}
	failBeforeDNSConnect(&f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0], token)
	methodThread(t, f)
	if f.api.attempts[len(f.api.attempts)-1].Envelope.Report.Attempt != 1 {
		t.Fatal("expected the already fenced DNS generation")
	}
	for i, program := range [][]byte{[]byte("fourth reviewed program"), []byte("fifth reviewed program")} {
		before := len(f.api.attempts)
		old := f.api.attempts[before-1].Envelope
		failure := []string{"marker_size_rejected", "unresolved_history_order_site"}[i]
		card, post := chainedProposal(t, f, cards, program, failure)
		methodThread(t, f)
		if len(f.api.attempts) != before+1 {
			t.Fatal("expected one new generation", i, len(f.api.attempts))
		}
		now := f.api.attempts[before].Envelope
		if now.Predecessor != card.StoppedRun || now.Anchor != post.ID || now.Report.Attempt != 0 ||
			now.Report.Method.StoppedRun != card.StoppedRun || !now.Report.Method.Previous.Match(*old.Report.Method) ||
			now.Report.Prior.SHA != attachments.Hash(checkpoint) || *now.Report.Prior != *old.Report.Prior ||
			now.AccessContext.InvocationID == old.AccessContext.InvocationID || now.AccessContext.Subject != old.AccessContext.Subject ||
			!slices.Equal(now.AccessProof.AudienceSubjects, old.AccessProof.AudienceSubjects) || reportRank(now.Report)[1] != 3+i {
			t.Fatal("lost lineage, identity, current audience or the confirmed archive", i)
		}
		s, r, token = f.stage(t)
		if code, data := f.call(t, s.ID, r.ID, token, "method", "", nil); code != http.StatusOK || !bytes.Equal(data, program) {
			t.Fatal("executable mismatch", i, code)
		}
		f.api.decisions = nil
		if code, data := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != http.StatusOK ||
			!bytes.Equal(checkpoint, data) || !slices.Equal(f.api.decisions, []string{"restore", "restore"}) {
			t.Fatal("could not restore the exact prior receipt under fresh authority", i, code)
		}
		if i == 0 {
			checkpoint = methodCheckpoint(t, f, now.Report.Number, int(now.Report.Prior.Position)+1)
			publishMethodResult(t, f, reportjob.CheckpointName, checkpoint)
			methodThread(t, f)
		} else {
			posts, uploads := f.mm.calls, f.mm.uploads
			publishMethodResult(t, f, reportjob.WorkbookName, methodWorkbook(t))
			methodThread(t, f)
			methodThread(t, f)
			if f.mm.calls != posts+1 || f.mm.uploads != uploads+1 || len(f.api.attempts) != before+1 {
				t.Fatal("duplicated final result")
			}
		}
	}
}

func TestChainedMethodRejectsUnboundTransitions(t *testing.T) {
	for _, fault := range []string{"rollback", "changed-command", "wrong-run", "unknown-outcome", "lost-receipt", "changed-file", "different-reason", "changed-audience", "pending-output"} {
		t.Run(fault, func(t *testing.T) {
			f, cards, _ := chainedFixture(t)
			s, r, token := f.stage(t)
			env := f.api.attempts[len(f.api.attempts)-1].Envelope
			a, post := chainedProposal(t, f, cards, []byte("possible fourth program"), "marker_size_rejected")
			last := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0]
			switch fault {
			case "rollback":
				a.To = env.Report.Method.Previous.To
			case "wrong-run":
				a.StoppedRun = uuid.NewString()
			case "different-reason":
				a.Failure = "unresolved_history_order_site"
			case "changed-command":
				for i := range f.mm.posts {
					if f.mm.posts[i].ID == env.Report.Method.Previous.Post {
						f.mm.posts[i].EditAt = 1
					}
				}
			case "unknown-outcome":
				last.Hooks[0].Output += reportSourceMarker(token, r.ID, "attempted-submission", "report-submission-v1")
			case "lost-receipt":
				for i := range f.mm.posts {
					if f.mm.posts[i].ID == env.Report.Prior.Post {
						f.mm.posts[i].FileIDs = nil
					}
				}
			case "changed-file":
				f.mm.data[post.FileIDs[0]] = []byte("different program")
			case "changed-audience":
				f.mm.audience = append(f.mm.audience, strings.Repeat("z", 26))
			case "pending-output":
				stopped := *last
				*last = r
				f.e.MM = completedUploadWithLostResponse{f.mm}
				before := f.mm.uploads
				if code, _ := f.call(t, s.ID, r.ID, token, "result", reportjob.WorkbookName, methodWorkbook(t)); code == http.StatusOK || f.mm.uploads != before+1 {
					t.Fatal("failed to simulate unknown upload outcome")
				}
				*last = stopped
			}
			cards[env.Report.Method.Approval] = a
			for i := range f.mm.posts {
				if f.mm.posts[i].ID == post.ID {
					f.mm.posts[i].Message = a.Command(f.e.Bot.Username)
				}
			}
			before, uploads := len(f.api.attempts), f.mm.uploads
			_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if len(f.api.attempts) != before || f.mm.uploads != uploads {
				t.Fatal("admitted an unverified method")
			}
		})
	}
}
