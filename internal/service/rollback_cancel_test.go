package service

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

type rollbackHistory struct {
	keyedHistory
	old     conversation.Key
	history conversation.Snapshot
}

func (a rollbackHistory) Snapshot(ctx context.Context, k conversation.Key) (conversation.Snapshot, error) {
	if k == a.old {
		return a.history, nil
	}
	return a.keyedHistory.Snapshot(ctx, k)
}

func TestRollbackCancel(t *testing.T) {
	dir := os.Getenv("TEST_HOLD_DIR")
	if dir == "" {
		t.Skip("requires installer fixture")
	}
	e, core, mm, old, w := participantFixture(t, "finance")
	e.Bot.IsBot = true
	w.ID = "test"
	old.Workflow = w.ID
	old.Root = strings.Repeat("t", 26)
	mm.posts[0].ID = old.Root
	original := mm.posts[0]
	e.Config.Workflows = []config.Workflow{w}
	e.Config.WorkflowsDir = dir
	e.API = keyedHistory{recovery38Core{core}, old}
	boot := func() {
		e = restartReader(e)
		m := Manager{Config: e.Config, connections: map[config.Endpoint]connection{{}: {runtime: &Runtime{Engine: e}}}}
		if err := m.startup(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	poll := func(k conversation.Key) {
		t.Helper()
		if err := e.Thread(t.Context(), w, k, mm.channel, true); err != nil {
			t.Fatal(err)
		}
	}
	boot()
	poll(old)
	if len(core.submitted) != 1 {
		t.Fatal("missing initial admission")
	}
	s := &core.snapshot.Sessions[0]
	s.ExternalKey = old.External()
	r, input := &s.Runs[0], &s.Messages[len(s.Messages)-1]
	r.Status, r.CancelRequested, input.Delivery = "cancelled", true, "rejected"
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(input.Metadata, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc, "cancellation_journal")
	input.Metadata, _ = json.Marshal(doc)
	history := core.snapshot
	before, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	core.snapshot = conversation.Snapshot{}
	fresh := old
	fresh.Root = strings.Repeat("u", 26)
	e.API = rollbackHistory{keyedHistory{recovery38Core{core}, fresh}, old, history}
	q := original
	q.ID, q.Message, q.CreateAt = fresh.Root, "@orpheus next", 9000
	next := []mattermost.Post{q}
	for step := range 3 {
		boot()
		mm.posts = []mattermost.Post{original}
		poll(old)
		i, o, _ := e.queues()
		if i != 3 || o != 1 || mm.calls != step/2 || core.cancelled != 0 || len(core.attempts) != min(step+1, 2) {
			t.Fatal("unsafe rollback", step, i, o, mm.calls, core.cancelled, len(core.attempts))
		}
		mm.posts = next
		if step == 1 {
			finishOrdinary(core, fresh)
		}
		poll(fresh)
		next = mm.posts
		if len(core.submitted) != 2 || len(core.attempts) != 2 || core.submitted[1].Envelope.Anchor != q.ID || core.submitted[1].Envelope.AccessProof == nil || core.cancelled != 0 {
			t.Fatal("new admission or replay")
		}
	}
	after, err := json.Marshal(history)
	if err != nil || !bytes.Equal(before, after) || mm.calls != 1 || next[len(next)-1].Message != ordinaryAnswer || next[len(next)-1].RootID != fresh.Root || len(core.snapshot.Sessions[0].Runs[0].Deliveries) != 1 {
		t.Fatal("history or delivery")
	}
	t.Log("held=3 unknown=1 repeat_cancel=0 repeat_submit=0 new=1 replies=1")
}
