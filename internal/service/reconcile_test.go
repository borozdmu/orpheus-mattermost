package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/sandbox"
	api "github.com/orpheus-agents/orpheus/client"
)

type fakeAPI struct {
	API
	snapshot  conversation.Snapshot
	submitted []pending
	lost      bool
	cancelled int
}

func (f *fakeAPI) RecordDelivery(_ context.Context, _, _ string, id uuid.UUID, b api.DeliveryUpdate) (api.DeliveryDecision, error) {
	a := api.DeliveryAttempt{AttemptID: id, PartID: b.PartID, Part: b.Part, Parts: b.Parts, Reason: api.DeliveryAttemptReason(b.Action), ReplyID: b.ReplyID}
	switch b.Action {
	case "claim":
		a.Status = "sending"
		a.Reason = "send_unconfirmed"
	case "receipt_verified":
		a.Status = "confirmed"
	case "send_unconfirmed":
		a.Status = "uncertain"
	default:
		a.Status = "failed"
	}
	return api.DeliveryDecision{Attempt: a, Send: b.Action == "claim"}, nil
}
func (f *fakeAPI) Snapshot(context.Context, conversation.Key) (conversation.Snapshot, error) {
	return f.snapshot, nil
}
func (f *fakeAPI) Cancel(context.Context, string, string) error { f.cancelled++; return nil }
func (f *fakeAPI) Submit(_ context.Context, w config.Workflow, env conversation.Envelope, messages []conversation.InputMessage, sid, rid, pred string) (conversation.Accepted, error) {
	f.submitted = append(f.submitted, pending{Workflow: w, Envelope: env, Messages: messages, Session: sid, Run: rid, Predecessor: pred})
	if sid == "" {
		sid = uuid.NewString()
		f.snapshot.Sessions = append(f.snapshot.Sessions, conversation.Session{ID: sid, AllowMultipleRuns: w.Access.MultipleRuns(), Revision: w.EffectiveRevision, MaxTokens: 1000000})
	}
	s := &f.snapshot.Sessions[len(f.snapshot.Sessions)-1]
	if rid == "" {
		rid = uuid.NewString()
		s.LastRunRevision = env.Revision
		s.Runs = append(s.Runs, conversation.Run{ID: rid, SessionID: sid, Status: "running", Number: len(s.Runs) + 1, Hooks: []conversation.Hook{{Name: "before_run", Status: "completed"}}})
	}
	var mid string
	for i, input := range messages {
		mid = uuid.NewString()
		m := conversation.Message{ID: mid, RunID: rid, Role: "user", Text: input.Text, Delivery: "delivered", Position: len(s.Messages)}
		if i == len(messages)-1 {
			m.Metadata = testMetadata(env)
			m.ExternalKey = env.Key().MessageKey(env.Anchor)
		}
		s.Messages = append(s.Messages, m)
	}
	if f.lost {
		f.lost = false
		return conversation.Accepted{}, errors.New("lost response")
	}
	return conversation.Accepted{SessionID: sid, RunID: rid, MessageID: mid}, nil
}

type fakeSource struct {
	refusals map[string][][]string
	MM
	posts []mattermost.Post
	bot   string
	email string
	calls int
}

func (f *fakeSource) Thread(context.Context, string) ([]mattermost.Post, error) { return f.posts, nil }
func (f *fakeSource) User(_ context.Context, id string) (mattermost.User, error) {
	return mattermost.User{ID: id, Username: "human", Email: f.email}, nil
}
func (f *fakeSource) Files(_ context.Context, id string) ([]mattermost.FileInfo, error) {
	var files []mattermost.FileInfo
	for _, post := range f.posts {
		if post.ID == id {
			for _, file := range post.FileIDs {
				files = append(files, mattermost.FileInfo{ID: file, PostID: id, Name: "image.png", MIME: "image/png", Size: 3})
			}
		}
	}
	return files, nil
}
func (f *fakeSource) Typing(context.Context, string, string) error { return nil }
func (f *fakeSource) Create(_ context.Context, p mattermost.CreatePost) (mattermost.Post, error) {
	f.calls++
	raw, _ := json.Marshal(p.Props)
	var props map[string]json.RawMessage
	_ = json.Unmarshal(raw, &props)
	post := mattermost.Post{ID: fmt.Sprintf("%026d", 1000+f.calls), RootID: p.RootID, ChannelID: p.ChannelID, UserID: f.bot, CreateAt: time.Now().UnixMilli(), Message: p.Message, Props: props, FileIDs: p.FileIDs}
	f.posts = append(f.posts, post)
	return post, nil
}

type fakeSandbox struct{ prepared int }

func (f *fakeSandbox) Prepare(context.Context, conversation.Session, conversation.Run, config.Workflow, attachments.Request) error {
	f.prepared++
	return nil
}
func fixture(t *testing.T) (*Engine, *fakeAPI, *fakeSource, *fakeSandbox, conversation.Key) {
	t.Helper()
	t.Setenv("ORPHEUS_BASE_URL", "http://orpheus:8080")
	t.Setenv("WORKFLOWS_DIR", "../../workflows")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Workflows[0].Since = time.Unix(0, 0)
	key := conversation.Key{Source: "chat", Workflow: cfg.Workflows[0].ID, Channel: "cccccccccccccccccccccccccc", Root: "rrrrrrrrrrrrrrrrrrrrrrrrrr"}
	mm := &fakeSource{bot: "aaaaaaaaaaaaaaaaaaaaaaaaaa", posts: []mattermost.Post{{ID: key.Root, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh", Message: "@orpheus ORIGINAL_REQUEST_BODY", CreateAt: 1000}}}
	api := &fakeAPI{}
	box := &fakeSandbox{}
	engine := &Engine{Config: cfg, MM: mm, API: api, Sandbox: box, Bot: mattermost.User{ID: mm.bot, Username: "orpheus"}}
	return engine, api, mm, box, key
}
func TestZeroBatchWindowSubmitsImmediately(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	// A server clock slightly ahead must not delay a zero-window request.
	mm.posts[0].CreateAt = time.Now().Add(time.Second).UnixMilli()
	w := e.Config.Workflows[0]
	w.MessageBatchWindow = 0
	if err := e.Thread(t.Context(), w, key, mattermost.Channel{ID: key.Channel, Type: "O"}, true); err != nil {
		t.Fatal(err)
	}
	if len(api.submitted) != 1 || api.submitted[0].Envelope.Anchor != key.Root {
		t.Fatal("zero-window trigger was not submitted immediately")
	}
}
func TestLostAdmissionRecoveredFromHistory(t *testing.T) {
	e, api, _, _, key := fixture(t)
	api.lost = true
	w := e.Config.Workflows[0]
	channel := mattermost.Channel{ID: key.Channel, Type: "O"}
	if err := e.Thread(t.Context(), w, key, channel, true); err == nil {
		t.Fatal("expected uncertain POST")
	}
	e = &Engine{Config: e.Config, MM: e.MM, API: api, Sandbox: e.Sandbox, Bot: e.Bot}
	if err := e.Thread(t.Context(), w, key, channel, true); err != nil {
		t.Fatal(err)
	}
	if len(api.submitted) != 1 {
		t.Fatal("duplicate agent run")
	}
	if !strings.Contains(joinedInput(api.submitted[0].Messages), "ORIGINAL_REQUEST_BODY") {
		t.Fatal("user body truncated")
	}
}
func TestClarificationPreparesWithoutNewRun(t *testing.T) {
	e, api, mm, box, key := fixture(t)
	w := e.Config.Workflows[0]
	channel := mattermost.Channel{ID: key.Channel, Type: "O"}
	if err := e.Thread(t.Context(), w, key, channel, true); err != nil {
		t.Fatal(err)
	}
	mm.posts = append(mm.posts, mattermost.Post{ID: "ssssssssssssssssssssssssss", RootID: key.Root, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh", Message: "@orpheus clarification", CreateAt: 4000})
	if err := e.Thread(t.Context(), w, key, channel, true); err != nil {
		t.Fatal(err)
	}
	if box.prepared != 0 || len(api.snapshot.Sessions[0].Runs) != 1 || api.submitted[1].Envelope.Kind != "clarification" {
		t.Fatal("clarification created a run")
	}
}

func TestAcceptedClarificationStatesSurviveRestart(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	w := e.Config.Workflows[0]
	mm.email = "original@example.com"
	ch := mattermost.Channel{ID: key.Channel, Type: "O", Name: "original-channel"}
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	mm.posts = append(mm.posts, mattermost.Post{ID: "ssssssssssssssssssssssssss", RootID: key.Root, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh", Message: "@orpheus follow-up", CreateAt: 4000})
	api.lost = true
	if err := e.Thread(t.Context(), w, key, ch, true); err == nil {
		t.Fatal("expected lost clarification response")
	}
	acceptedText := api.snapshot.Sessions[0].Messages[1].Text
	if !strings.Contains(acceptedText, "original@example.com") || !strings.Contains(acceptedText, "original-channel") {
		t.Fatal("accepted clarification missing original identity")
	}
	mm.email, ch.Name = "changed@example.com", "renamed-channel"
	for _, status := range []string{"pending", "sending", "uncertain", "delivered"} {
		api.snapshot.Sessions[0].Messages[1].Delivery = status
		e = &Engine{Config: e.Config, MM: mm, API: api, Bot: e.Bot}
		if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
			t.Fatal(status, err)
		}
		if len(api.submitted) != 2 || len(api.snapshot.Sessions[0].Runs) != 1 {
			t.Fatal("accepted clarification resubmitted", status)
		}
	}
	// Exercise the alternative terminal outcome: only proven rejection permits
	// one transfer after normal completion, carrying the original message key.
	message := &api.snapshot.Sessions[0].Messages[1]
	message.Delivery, message.Error = "rejected", "run_finished_before_delivery"
	predecessor := message.ID
	api.snapshot.Sessions[0].Runs[0].Status = "completed"
	for range 2 {
		e = &Engine{Config: e.Config, MM: mm, API: api, Bot: e.Bot}
		if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(api.submitted) != 3 || len(api.snapshot.Sessions[0].Runs) != 2 || api.submitted[2].Envelope.Predecessor != predecessor {
		t.Fatal("rejected clarification was not transferred exactly once")
	}
	if got := api.submitted[2].Messages; len(got) != 1 || got[0].Text != acceptedText {
		t.Fatalf("transfer changed accepted identity: %+v", got)
	}
}
func TestScopeRevocationCancelsAndSuppressesDelivery(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	w := e.Config.Workflows[0]
	ch := mattermost.Channel{ID: key.Channel, Type: "O"}
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	if err := e.Thread(t.Context(), w, key, ch, false); err != nil {
		t.Fatal(err)
	}
	if api.cancelled != 1 || mm.calls != 0 {
		t.Fatal("revocation not respected")
	}
}

func TestFinalizingScopeRevocationSuppressesReadyAnswer(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	w := e.Config.Workflows[0]
	ch := mattermost.Channel{ID: key.Channel, Type: "O"}
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	s := &api.snapshot.Sessions[0]
	s.Runs[0].Status = "finalizing"
	s.Messages = append(s.Messages, conversation.Message{ID: "answer", RunID: s.Runs[0].ID, Role: "assistant", Kind: "answer", Text: "must not be published", Position: 1})
	if err := e.Thread(t.Context(), w, key, ch, false); err != nil {
		t.Fatal(err)
	}
	s.Runs[0].Status = "completed"
	if err := e.Thread(t.Context(), w, key, ch, false); err != nil {
		t.Fatal(err)
	}
	if api.cancelled != 1 || mm.calls != 0 {
		t.Fatal("revoked channel received an answer")
	}
}

func TestLostAdmissionWithEditedPostAndNewRevisionDoesNotResubmit(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	w := e.Config.Workflows[0]
	w.Services = []string{"gitlab"}
	ch := mattermost.Channel{ID: key.Channel, Type: "O"}
	api.lost = true
	if err := e.Thread(t.Context(), w, key, ch, true); err == nil {
		t.Fatal("expected uncertain POST")
	}
	mm.posts[0].Message = "@orpheus edited request"
	mm.posts[0].EditAt = 2000
	w.EffectiveRevision = "new-revision"
	w.Services = []string{"redmine"}
	e = &Engine{Config: e.Config, MM: mm, API: api, Bot: e.Bot}
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	if len(api.submitted) != 1 || !strings.Contains(joinedInput(api.submitted[0].Messages), "ORIGINAL_REQUEST_BODY") || !slices.Equal(api.submitted[0].Workflow.Services, []string{"gitlab"}) {
		t.Fatal("accepted envelope replaced after restart")
	}
}
func TestTerminalReplayPublishesOnceBeforeNextRun(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	w := e.Config.Workflows[0]
	ch := mattermost.Channel{ID: key.Channel, Type: "O"}
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	s := &api.snapshot.Sessions[0]
	s.Runs[0].Status = "completed"
	s.Runs[0].FinalMessageID = uuid.NewString()
	s.Messages = append(s.Messages, conversation.Message{ID: s.Runs[0].FinalMessageID, RunID: s.Runs[0].ID, Role: "assistant", Kind: "answer", Position: 1, Text: "answer"})
	for range 2 {
		if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
			t.Fatal(err)
		}
	}
	if mm.calls != 1 || len(api.submitted) != 1 {
		t.Fatal("replay duplicated work")
	}
}

func TestThreadRespectsSessionRunPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, status, sandbox string
		multiple              bool
	}{
		{name: "reusable", status: "completed", sandbox: "paused", multiple: true},
		{name: "multi_deleting", status: "completed", sandbox: "deleting", multiple: true},
		{name: "multi_deleted", status: "completed", sandbox: "deleted", multiple: true},
		{name: "multi_unavailable", status: "completed", sandbox: "unavailable", multiple: true},
		{name: "single_before_cleanup", status: "completed", sandbox: "ready"},
		{name: "single_deleting", status: "completed", sandbox: "deleting"},
		{name: "single_deleted", status: "completed", sandbox: "deleted"},
		{name: "single_clarification", status: "running", sandbox: "ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, api, mm, _, key := fixture(t)
			w := e.Config.Workflows[0]
			ch := mattermost.Channel{ID: key.Channel, Type: "O"}
			if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
				t.Fatal(err)
			}
			s := &api.snapshot.Sessions[0]
			s.AllowMultipleRuns, s.SandboxState = tc.multiple, tc.sandbox
			s.Runs[0].Status = tc.status
			sid, rid := s.ID, s.Runs[0].ID
			mm.posts = append(mm.posts, mattermost.Post{ID: "ssssssssssssssssssssssssss", RootID: key.Root, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh", Message: "@orpheus follow-up question", CreateAt: 4000})
			// Reconciliation after restart must use the policy read from history.
			e = &Engine{Config: e.Config, MM: mm, API: api, Bot: e.Bot}
			if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
				t.Fatal(err)
			}
			if len(api.submitted) != 2 {
				t.Fatal("follow-up was not submitted", len(api.submitted))
			}
			got := api.submitted[1]
			wantSession, wantRun := "", ""
			if tc.multiple && tc.sandbox == "paused" || tc.status == "running" {
				wantSession = sid
			}
			if tc.status == "running" {
				wantRun = rid
			}
			if got.Session != wantSession || got.Run != wantRun {
				t.Fatalf("wrong follow-up target: session=%q run=%q, want session=%q run=%q", got.Session, got.Run, wantSession, wantRun)
			}
		})
	}
}

func TestMissingExportHasDurableFailureReceipt(t *testing.T) {
	e, api, mm, box, key := fixture(t)
	w := e.Config.Workflows[0]
	ch := mattermost.Channel{ID: key.Channel, Type: "O"}
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	s := &api.snapshot.Sessions[0]
	s.Runs[0].Status = "completed"
	s.Runs[0].AgentStatus = "completed"
	for range 2 {
		if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
			t.Fatal(err)
		}
	}
	if box.prepared != 0 || mm.calls != 1 {
		t.Fatal("unbounded export retry", box.prepared, mm.calls)
	}
}

func TestUnacceptedClarificationRetargetsAfterSandboxLoss(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	w := e.Config.Workflows[0]
	ch := mattermost.Channel{ID: key.Channel, Type: "O"}
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	old := api.snapshot.Sessions[0]
	reply := mattermost.Post{ID: "ssssssssssssssssssssssssss", RootID: key.Root, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh", Message: "@orpheus remaining question", CreateAt: 4000}
	mm.posts = append(mm.posts, reply)
	env := api.submitted[0].Envelope
	env.Anchor, env.TriggerIDs, env.Kind = reply.ID, []string{reply.ID}, "clarification"
	e.set(key, pending{Workflow: w, Envelope: env, Messages: []conversation.InputMessage{{Text: reply.Message}}, Session: old.ID, Run: old.Runs[0].ID})
	api.snapshot.Sessions[0].Runs[0].Status = "completed"
	api.snapshot.Sessions[0].SandboxState = "unavailable"
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	if len(api.submitted) != 2 {
		t.Fatal("input was lost")
	}
	got := api.submitted[1]
	if got.Session != "" || got.Run != "" || got.Envelope.Kind != "initial" || got.Predecessor != old.Runs[0].ID {
		t.Fatal("reused obsolete admission", got.Session, got.Run, got.Predecessor)
	}
}

func TestEditedRejectedInputCanBeAdmitted(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	w := e.Config.Workflows[0]
	e.Config.MaxRequestBytes = 4096
	mm.posts[0].Message = "@orpheus " + strings.Repeat("large ", 2000)
	channel := mattermost.Channel{ID: key.Channel, Type: "O"}
	for range 2 {
		if err := e.Thread(t.Context(), w, key, channel, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(api.submitted) != 0 || mm.calls != 1 {
		t.Fatal("rejection not durable")
	}
	mm.posts[0].Message = "@orpheus fixed"
	mm.posts[0].UpdateAt = 2000
	if err := e.Thread(t.Context(), w, key, channel, true); err != nil {
		t.Fatal(err)
	}
	if len(api.submitted) != 1 {
		t.Fatal("edited rejected post remains blocked")
	}
}
func TestPendingRunRebuildsAfterTokenExhaustion(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	w := e.Config.Workflows[0]
	old := conversation.Session{ID: uuid.NewString(), AllowMultipleRuns: true, Revision: w.EffectiveRevision, MaxTokens: 100, TotalTokens: 100, SandboxState: "paused"}
	api.snapshot.Sessions = []conversation.Session{old}
	e.set(key, pending{Workflow: w, Session: old.ID, Envelope: conversation.Envelope{Anchor: mm.posts[0].ID}})
	if err := e.Thread(t.Context(), w, key, mattermost.Channel{ID: key.Channel, Type: "O"}, true); err != nil {
		t.Fatal(err)
	}
	if len(api.submitted) != 1 || api.submitted[0].Session != "" || api.submitted[0].Envelope.Request.PreviousIndex != "" {
		t.Fatal("unaccepted input retried against exhausted session")
	}
}

func TestClarificationAttachmentsUseOptionalSDKOrWaitForNextRun(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			e, api, mm, box, key := fixture(t)
			if !enabled {
				e.Sandbox = nil
			}
			w := e.Config.Workflows[0]
			ch := mattermost.Channel{ID: key.Channel, Type: "O"}
			if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
				t.Fatal(err)
			}
			mm.posts = append(mm.posts, mattermost.Post{ID: "ssssssssssssssssssssssssss", RootID: key.Root, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh", Message: "@orpheus inspect image", CreateAt: 4000, FileIDs: []string{"ffffffffffffffffffffffffff"}})
			if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
				t.Fatal(err)
			}
			if enabled {
				if len(api.submitted) != 2 || box.prepared != 1 || api.submitted[1].Run == "" {
					t.Fatal("attachment clarification not prepared before submission")
				}
				return
			}
			if len(api.submitted) != 1 || box.prepared != 0 {
				t.Fatal("attachment delivered without preparation")
			}
			if _, ok := e.get(key); ok {
				t.Fatal("deferred batch frozen before admission")
			}
			api.snapshot.Sessions[0].Runs[0].Status = "completed"
			if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
				t.Fatal(err)
			}
			if len(api.submitted) != 2 || api.submitted[1].Run != "" || len(api.submitted[1].Envelope.Request.Files) != 1 {
				t.Fatal("deferred file lost instead of entering next before_run")
			}
		})
	}
}
func TestTextClarificationNeedsNoSandboxAccess(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	e.Sandbox = nil
	w := e.Config.Workflows[0]
	ch := mattermost.Channel{ID: key.Channel, Type: "O"}
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	mm.posts = append(mm.posts, mattermost.Post{ID: "ssssssssssssssssssssssssss", RootID: key.Root, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh", Message: "@orpheus additional text", CreateAt: 4000})
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	if len(api.submitted) != 2 || api.submitted[1].Run == "" || len(api.submitted[1].Envelope.Request.Files) != 0 {
		t.Fatal("text clarification unexpectedly needs file preparation")
	}
	api.snapshot.Sessions[0].Runs[0].Status = "completed"
	mm.posts = append(mm.posts, mattermost.Post{ID: "tttttttttttttttttttttttttt", RootID: key.Root, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh", Message: "@orpheus next", CreateAt: 7000})
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	if len(api.submitted) != 3 || len(api.submitted[2].Envelope.Request.DeliveredBatches) != 0 {
		t.Fatal("next index references nonexistent text-only manifest")
	}
}

func TestAttachmentClarificationLimitSurvivesRestartAndDefersWholeBatch(t *testing.T) {
	e, api, mm, box, key := fixture(t)
	w := e.Config.Workflows[0]
	ch := mattermost.Channel{ID: key.Channel, Type: "O"}
	reconcile := func() {
		t.Helper()
		if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
			t.Fatal(err)
		}
	}
	addPost := func(i int, file bool) {
		post := mattermost.Post{ID: fmt.Sprintf("%026d", i+1), RootID: key.Root, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh", Message: "@orpheus inspect", CreateAt: int64(4000 + i*3000)}
		if file {
			post.FileIDs = []string{fmt.Sprintf("%026d", i+100)}
		}
		mm.posts = append(mm.posts, post)
	}
	reconcile()
	for i := range maxAttachmentClarifications {
		addPost(i, true)
		reconcile()
	}
	if box.prepared != maxAttachmentClarifications || len(api.submitted) != maxAttachmentClarifications+1 {
		t.Fatal("attachment limit reached too early")
	}
	// A restarted connector derives the quota from durable admission history.
	e = &Engine{Config: e.Config, MM: mm, API: api, Sandbox: box, Bot: e.Bot}
	addPost(maxAttachmentClarifications, false)
	reconcile()
	if len(api.submitted) != maxAttachmentClarifications+2 {
		t.Fatal("text-only clarification consumed the attachment quota")
	}
	addPost(maxAttachmentClarifications+1, true)
	deferredID := mm.posts[len(mm.posts)-1].ID
	for range 2 {
		reconcile()
	}
	if box.prepared != maxAttachmentClarifications || len(api.submitted) != maxAttachmentClarifications+2 {
		t.Fatal("over-limit batch prepared or submitted to active run")
	}
	if _, frozen := e.get(key); frozen {
		t.Fatal("over-limit batch frozen before admission")
	}
	api.snapshot.Sessions[0].Runs[0].Status = "completed"
	reconcile()
	last := api.submitted[len(api.submitted)-1]
	if len(api.submitted) != maxAttachmentClarifications+3 || last.Run != "" || last.Envelope.Anchor != deferredID || len(last.Envelope.Request.Files) != 1 {
		t.Fatal("over-limit batch did not enter next run intact")
	}
	if len(last.Envelope.Request.DeliveredBatches) != maxAttachmentClarifications {
		t.Fatal("previously delivered attachments were truncated")
	}
	for i, ref := range last.Envelope.Request.DeliveredBatches {
		if ref != api.submitted[i+1].Envelope.Request.BatchRef() {
			t.Fatal("clarification reference differs from accepted history")
		}
	}
	// The next run has its own quota.
	addPost(maxAttachmentClarifications+2, true)
	reconcile()
	if box.prepared != maxAttachmentClarifications+1 || api.submitted[len(api.submitted)-1].Run == "" {
		t.Fatal("attachment quota did not reset for the next run")
	}
}

func TestRejectedRootDoesNotRetryAfterRepliesOrReactions(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	e.Config.MaxRequestBytes = 4096
	mm.posts[0].Message = "@orpheus " + strings.Repeat("huge", 2000)
	for i := range 5 {
		mm.posts[0].UpdateAt = int64(10000 + i)
		mm.posts[0].Metadata = json.RawMessage(fmt.Sprintf(`{"reply_count":%d}`, i))
		if err := e.Thread(t.Context(), e.Config.Workflows[0], key, mattermost.Channel{ID: key.Channel, Type: "O"}, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(api.submitted) != 0 || mm.calls != 1 {
		t.Fatal("root rejection repeated", mm.calls)
	}
}
func previousFileSession(t *testing.T) (*Engine, *fakeAPI, *fakeSource, conversation.Key, mattermost.Channel) {
	t.Helper()
	e, a, mm, _, key := fixture(t)
	ch := mattermost.Channel{ID: key.Channel, Type: "O"}
	w := e.Config.Workflows[0]
	old := w
	// Accepted assistant workflow with the previous embedded files.py.
	old.EffectiveRevision = "1:95d81b68bf2e376d9c373c72c6eec622f9cc14d6515281aafe01b60ce9fc554a"
	if err := e.Thread(t.Context(), old, key, ch, true); err != nil {
		t.Fatal(err)
	}
	s := &a.snapshot.Sessions[0]
	s.FileScriptRefresh = true
	s.FileScriptAttempts = &[]api.FileScriptAttempt{}
	s.Hooks = conversation.FileHooks{Before: sandbox.PreviousBeforeRunSHA256, After: sandbox.PreviousAfterRunSHA256, TimeoutSeconds: w.HookTimeoutSeconds}
	mm.posts = append(mm.posts, mattermost.Post{ID: strings.Repeat("z", 26), RootID: key.Root, ChannelID: key.Channel, UserID: mm.posts[0].UserID, CreateAt: 4000, Message: "@orpheus continue my draft"})
	return e, a, mm, key, ch
}

func TestPreviousFileScriptsKeepThreadSession(t *testing.T) {
	e, a, mm, key, ch := previousFileSession(t)
	w := e.Config.Workflows[0]
	s := &a.snapshot.Sessions[0]
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil || len(a.submitted) != 1 {
		t.Fatal("interrupted an active run with old scripts", err)
	}
	s.Latest().Status = "completed"
	first := s.Latest().ID
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	if len(a.submitted) != 2 || a.submitted[1].Session != s.ID || len(a.snapshot.Sessions) != 1 {
		t.Fatal("file-only update abandoned the workspace")
	}
	next := a.submitted[1]
	scripts := next.Envelope.FileScripts
	if scripts == nil || scripts.ExpectedBeforeRunSha256 != s.Hooks.Before || scripts.ExpectedAfterRunSha256 != s.Hooks.After ||
		scripts.BeforeRun != sandbox.BeforeRun() || scripts.AfterRun != sandbox.AfterRun() {
		t.Fatal("wrong file script update")
	}
	if next.Run != "" || next.Envelope.Revision != w.EffectiveRevision || next.Envelope.Request.PreviousIndex != attachments.IndexPath(first) ||
		next.Envelope.Request.PreviousBatch != a.submitted[0].Envelope.Request.BatchRef() {
		t.Fatal("wrong run or lost accepted file history")
	}
	s.Hooks.Before = attachments.Hash([]byte(scripts.BeforeRun))
	s.Hooks.After = attachments.Hash([]byte(scripts.AfterRun))
	for i := range 2 {
		if i == 1 {
			s.Latest().Status = "completed"
		}
		mm.posts = append(mm.posts, mattermost.Post{ID: fmt.Sprintf("%026d", i+1), RootID: key.Root, ChannelID: key.Channel, UserID: mm.posts[0].UserID, CreateAt: int64(7000 + i*3000), Message: "@orpheus continue"})
		if err := e.Thread(t.Context(), w, key, ch, true); err != nil || len(a.submitted) != i+3 {
			t.Fatal("lost clarification or subsequent run", err)
		}
		got := a.submitted[i+2]
		if got.Session != s.ID || (got.Run != "") != (i == 0) || got.Envelope.FileScripts != nil {
			t.Fatal("repeated transition or changed workspace")
		}
	}
}

func TestPreviousFileScriptsAfterReturn(t *testing.T) {
	e, a, _, key, ch := previousFileSession(t)
	w := e.Config.Workflows[0]
	s := &a.snapshot.Sessions[0]
	// This workspace started on the target, then ran the other approved
	// release. The latest run still owns its own commands.
	s.Revision = w.EffectiveRevision
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil || len(a.submitted) != 1 {
		t.Fatal("sent a clarification to a different release", err)
	}
	s.Latest().Status = "completed"
	s.Services = []string{"kord"}
	s.Hooks.ConnectorBefore = s.Hooks.Before
	s.Hooks.Before = attachments.Hash([]byte("previous command with installers\n"))
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil || len(a.submitted) != 2 {
		t.Fatal("return did not start", err)
	}
	got := a.submitted[1]
	if got.Session != s.ID || got.Envelope.FileScripts == nil || got.Envelope.FileScripts.ExpectedBeforeRunSha256 != s.Hooks.Before {
		t.Fatal("lost the original session or the full service installer digest")
	}
}

func TestPreviousFileScriptsUnavailable(t *testing.T) {
	for name, change := range map[string]func(*conversation.Session){
		"old Core":           func(s *conversation.Session) { s.FileScriptRefresh = false },
		"no attempt journal": func(s *conversation.Session) { s.FileScriptAttempts = nil },
		"unknown installer payload": func(s *conversation.Session) {
			s.Services = []string{"kord"}
			s.Hooks.Before = attachments.Hash([]byte("combined program"))
			s.Hooks.ConnectorBefore = attachments.Hash([]byte("unrelated first command"))
		},
		"missing installer payload digest": func(s *conversation.Session) {
			s.Services = []string{"kord"}
			s.Hooks.Before = attachments.Hash([]byte("combined program"))
		},
		"unexpected before": func(s *conversation.Session) { s.Hooks.Before = attachments.Hash([]byte("other")) },
		"missing after":     func(s *conversation.Session) { s.Hooks.After = "" },
		"extra hooks":       func(s *conversation.Session) { s.Hooks.Other = true },
		"wrong release": func(s *conversation.Session) {
			s.Hooks.Before = attachments.Hash([]byte(sandbox.BeforeRun()))
			s.Hooks.After = attachments.Hash([]byte(sandbox.AfterRun()))
		},
		"timeout": func(s *conversation.Session) { s.Hooks.TimeoutSeconds++ },
	} {
		t.Run(name, func(t *testing.T) {
			e, a, _, key, ch := previousFileSession(t)
			s := &a.snapshot.Sessions[0]
			s.Latest().Status = "completed"
			change(s)
			if err := e.Thread(t.Context(), e.Config.Workflows[0], key, ch, true); err == nil || len(a.submitted) != 1 {
				t.Fatal("unsupported transition sent or moved to another workspace")
			}
		})
	}
}

func TestPreviousFileScriptsNoResubmission(t *testing.T) {
	for _, result := range []string{"file_scripts_changed", "file_scripts_denied", "unconfirmed", "lost reply"} {
		t.Run(result, func(t *testing.T) {
			e, a, _, key, ch := previousFileSession(t)
			s := &a.snapshot.Sessions[0]
			s.Latest().Status = "completed"
			client := &accessAPI{fakeAPI: a}
			e.API = client
			switch result {
			case "lost reply":
				a.lost = true
			case "unconfirmed":
				client.failure = errors.New("connection closed")
			default:
				status := 409
				if result == "file_scripts_denied" {
					status = 403
				}
				client.failure = &orpheus.Error{Status: status, Code: result}
			}
			w := e.Config.Workflows[0]
			if err := e.Thread(t.Context(), w, key, ch, true); err == nil {
				t.Fatal("lost failure")
			}
			if result == "lost reply" {
				s.Hooks.Before = attachments.Hash([]byte(sandbox.BeforeRun()))
				s.Hooks.After = attachments.Hash([]byte(sandbox.AfterRun()))
			}
			err := e.Thread(t.Context(), w, key, ch, true)
			if (err == nil) != (result == "lost reply") || len(client.attempts) != 1 || len(a.snapshot.Sessions) != 1 {
				t.Fatal("uncertain transition repeated or accepted history lost", err)
			}
		})
	}
}

func TestFileScriptAttemptsSurviveRestartAndRebatch(t *testing.T) {
	for _, status := range []api.FileScriptAttemptStatus{"pending", "sending", "failed", "confirmed"} {
		for _, deleted := range []bool{false, true} {
			t.Run(fmt.Sprint(status, "/deleted=", deleted), func(t *testing.T) {
				e, a, mm, key, ch := previousFileSession(t)
				w := e.Config.Workflows[0]
				s := &a.snapshot.Sessions[0]
				s.Latest().Status = "completed"
				s.Latest().FinalMessageID = "previous"
				s.Messages = append(s.Messages, conversation.Message{ID: "previous", RunID: s.Latest().ID,
					Role: "assistant", Kind: "answer", Text: "previous answer", Position: 1})
				// The first post has since disappeared. The surviving second
				// post would now anchor another batch, possibly in a new session.
				held := mm.posts[1].ID
				first := strings.Repeat("x", 26)
				s.FileScriptAttempts = &[]api.FileScriptAttempt{{RequestKey: uuid.New(), Anchor: first, TriggerPostIds: []string{first, held}, Status: status}}
				if deleted {
					s.SandboxState = "deleted"
				}
				restarted := &Engine{Config: e.Config, MM: mm, API: a, Sandbox: e.Sandbox, Bot: e.Bot}
				if err := restarted.Thread(t.Context(), w, key, ch, true); err != nil || len(a.submitted) != 1 ||
					mm.calls != 1 || mm.posts[len(mm.posts)-1].Message != "previous answer" {
					t.Fatal("reserved input was replayed", len(a.submitted), mm.calls, err)
				}
				fresh := mm.posts[1]
				fresh.ID, fresh.Message = strings.Repeat("y", 26), "@orpheus independent"
				mm.posts = append(mm.posts, fresh)
				if err := restarted.Thread(t.Context(), w, key, ch, true); err != nil || len(a.submitted) != 2 {
					t.Fatal("independent input blocked", len(a.submitted), err)
				}
				next := a.submitted[1]
				if !slices.Equal(next.Envelope.TriggerIDs, []string{fresh.ID}) || slices.Contains(next.Envelope.ContextIDs, held) ||
					(next.Session == "") != deleted || (next.Envelope.FileScripts != nil) == deleted {
					t.Fatal("reserved input leaked into the next task or changed its destination")
				}
			})
		}
	}
}

func TestFileScriptAttemptFromEarlierSessionPrecedesFrozenInput(t *testing.T) {
	e, a, mm, key, ch := previousFileSession(t)
	w := e.Config.Workflows[0]
	s := &a.snapshot.Sessions[0]
	s.Latest().Status = "completed"
	id := mm.posts[1].ID
	e.set(key, pending{Workflow: w, Session: s.ID, toolAttempted: true,
		Envelope: conversation.Envelope{Anchor: id, TriggerIDs: []string{id}, FileScripts: &api.FileScripts{}}})
	a.snapshot.Sessions = append([]conversation.Session{{ID: uuid.NewString(), SandboxState: "deleted",
		FileScriptAttempts: &[]api.FileScriptAttempt{{RequestKey: uuid.New(), Anchor: id, TriggerPostIds: []string{id}, Status: "sending"}}}}, a.snapshot.Sessions...)
	fresh := mm.posts[1]
	fresh.ID, fresh.Message = strings.Repeat("n", 26), "@orpheus independent"
	mm.posts = append(mm.posts, fresh)
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil || len(a.submitted) != 2 || a.submitted[1].Envelope.Anchor != fresh.ID {
		t.Fatal("previous attempt repeated or held the independent task", err)
	}
}

func TestContinuationSkipsRunsWhoseIndexWasNeverPrepared(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		t.Run(fmt.Sprint(prepared), func(t *testing.T) {
			e, api, mm, _, key := fixture(t)
			w := e.Config.Workflows[0]
			ch := mattermost.Channel{ID: key.Channel, Type: "O"}
			if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
				t.Fatal(err)
			}
			first := api.snapshot.Sessions[0].Runs[0].ID
			if !prepared {
				api.snapshot.Sessions[0].Runs[0].Hooks = nil
			}
			api.snapshot.Sessions[0].Runs[0].Status = "failed"
			api.snapshot.Sessions[0].Runs[0].Error = "before_run_failed"
			for i := range 2 {
				mm.posts = append(mm.posts, mattermost.Post{ID: fmt.Sprintf("%026d", i+1), RootID: key.Root, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh", CreateAt: int64(4000 + i*3000), Message: "@orpheus next"})
				if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
					t.Fatal(err)
				}
				got := api.submitted[len(api.submitted)-1].Envelope.Request.PreviousIndex
				want := ""
				if prepared {
					want = attachments.IndexPath(first)
				}
				if got != want {
					t.Fatal("referenced nonexistent index", got, want)
				}
				ref := api.submitted[len(api.submitted)-1].Envelope.Request.PreviousBatch
				if prepared && ref != api.submitted[0].Envelope.Request.BatchRef() || !prepared && ref != "" {
					t.Fatal("recovery reference did not match the prepared initial request")
				}
				last := api.snapshot.Sessions[0].Latest()
				last.Hooks = nil
				last.Status = "failed"
				last.Error = "before_run_failed"
			}
		})
	}
}

type rejectedAPI struct {
	*fakeAPI
	code  string
	calls int
}

func (a *rejectedAPI) Submit(ctx context.Context, w config.Workflow, e conversation.Envelope, messages []conversation.InputMessage, sid, rid, pred string) (conversation.Accepted, error) {
	a.calls++
	if a.code != "" {
		return conversation.Accepted{}, &orpheus.Error{Status: 422, Code: a.code}
	}
	return a.fakeAPI.Submit(ctx, w, e, messages, sid, rid, pred)
}
func TestValidationErrorIsDurablyRejected(t *testing.T) {
	for _, code := range []string{"validation_error", "unknown_profile", "unknown_template", "unknown_service"} {
		t.Run(code, func(t *testing.T) {
			e, api, mm, _, key := fixture(t)
			bad := &rejectedAPI{fakeAPI: api, code: code}
			e.API = bad
			for range 3 {
				if err := e.Thread(t.Context(), e.Config.Workflows[0], key, mattermost.Channel{ID: key.Channel, Type: "O"}, true); err != nil {
					t.Fatal(err)
				}
			}
			if bad.calls != 1 || mm.calls != 1 {
				t.Fatal("invalid input retried", bad.calls, mm.calls)
			}
			bad.code = ""
			updated := e.Config.Workflows[0]
			updated.EffectiveRevision = "fixed-configuration"
			if err := e.Thread(t.Context(), updated, key, mattermost.Channel{ID: key.Channel, Type: "O"}, true); err != nil {
				t.Fatal(err)
			}
			if len(api.submitted) != 1 {
				t.Fatal("fixed configuration still blocked by old rejection")
			}
		})
	}
}

func TestClosedRunWaitsWithoutRetryingFinalizingTarget(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	w := e.Config.Workflows[0]
	ch := mattermost.Channel{ID: key.Channel, Type: "O"}
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	mm.posts = append(mm.posts, mattermost.Post{ID: "ssssssssssssssssssssssssss", RootID: key.Root, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh", CreateAt: 4000, Message: "@orpheus next"})
	bad := &rejectedAPI{fakeAPI: api, code: "run_not_accepting_messages"}
	e.API = bad
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	api.snapshot.Sessions[0].Runs[0].Status = "finalizing"
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	if bad.calls != 1 {
		t.Fatal("finalizing target retried")
	}
	api.snapshot.Sessions[0].Runs[0].Status = "completed"
	bad.code = ""
	if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
		t.Fatal(err)
	}
	if len(api.submitted) != 2 || api.submitted[1].Run != "" {
		t.Fatal("frozen clarification lost")
	}
}
