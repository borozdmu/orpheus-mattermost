package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	api "github.com/orpheus-agents/orpheus/client"
)

type lossJournal38 struct {
	recovery38Core
	offline bool
	actions []string
}

func (c *lossJournal38) RecordDelivery(ctx context.Context, sid, rid string, id uuid.UUID, b api.DeliveryUpdate) (api.DeliveryDecision, error) {
	c.actions = append(c.actions, string(b.Action))
	if c.offline {
		return api.DeliveryDecision{}, errors.New("journal down")
	}
	return c.recovery38Core.RecordDelivery(ctx, sid, rid, id, b)
}

type lossSource38 struct {
	*uncertainRefusalStore
	drop *lossJournal38
}

func (m *lossSource38) Audience(ctx context.Context, ch string) ([]string, error) {
	roster, err := m.accessSource.Audience(ctx, ch)
	if m.drop != nil && err == nil {
		m.drop.offline = true
		m.failBefore = true
	}
	return roster, err
}

// Process 1 sees a changed reader, then loses both denial writes. Only
// simulated external state survives. No Engine or map crosses the boundary.
func TestProcessLoss38(t *testing.T) {
	for _, agent := range []string{"mark", "devkord", "cxassist", "finance", "counsel"} {
		for _, fault := range []string{"denied", "read"} {
			t.Run(agent+"/"+fault, func(t *testing.T) { processLoss38(t, agent, fault) })
		}
	}
}

func processLoss38(t *testing.T, agent, fault string) {
	type state struct {
		Core        conversation.Snapshot
		Posts       []mattermost.Post
		Preferences map[string][][]string
	}
	path := os.Getenv("MM38_TEST_PHASE")
	first := path != ""
	if !first {
		path = filepath.Join(t.TempDir(), "synthetic.json")
		cmd := exec.Command(os.Args[0], "-test.run=^TestProcessLoss38$/^"+agent+"$/^"+fault+"$", "-test.v")
		cmd.Env = []string{"MM38_TEST_PHASE=" + path, "TMPDIR=" + filepath.Dir(path)}
		log, err := cmd.CombinedOutput()
		t.Log(string(log))
		if err != nil {
			t.Fatal(err)
		}
	}
	skillDirectory(t)
	e, core, mm, _, key, w := protectedFixture(t)
	w.AgentID, w.ParticipantRouting, w.PrivateChannels = agent, true, true
	w.Services = []string{"kord"}
	w.Access.VerifyAccountCards = true
	w.Access.ScopeContext = map[string]any{"agent_id": agent, "policy_space_id": "participants"}
	w.Access.IdentityProjection.ActorField = "actor_user_id"
	w.Access.IdentityProjection.AudienceField = "reader_user_ids"
	w.Mattermost.BaseURL = "https://synthetic.invalid"
	key.Source = w.Mattermost.Source(e.Bot.ID)
	journal := &lossJournal38{recovery38Core: recovery38Core{core}}
	store := &lossSource38{uncertainRefusalStore: &uncertainRefusalStore{accessSource: mm}}
	e.SourceID, e.Config.Workflows[0], e.API, e.MM = key.Source, w, journal, store
	mm.audience = append(mm.audience, strings.Repeat("n", 26))
	poll := func() {
		if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
			t.Fatal(err)
		}
	}
	if first {
		poll()
		if len(core.attempts) != 1 {
			t.Fatal("not accepted")
		}
		finishOrdinary(core, key)
		if fault == "read" {
			mm.fail = true
			if err := e.Thread(t.Context(), w, key, mm.channel, true); !errors.Is(err, errReviewPending) || mm.calls != 0 || store.writes != 0 {
				t.Fatal("temporary hold lost", err)
			}
		} else {
			mm.audience[2] = strings.Repeat("z", 26)
			store.drop = journal
			poll()
		}
		t.Logf("old process actions=%v receipts=%d preference_attempts=%d saved=%d posts=%d", journal.actions, len(core.snapshot.Sessions[0].Runs[0].Deliveries), store.writes, len(mm.refusals), mm.calls)
		if fault == "denied" && (!journal.offline || store.writes != 1 || mm.calls != 0 || len(mm.refusals) != 0 || len(journal.actions) == 0 || journal.actions[len(journal.actions)-1] != "audience_revoked") {
			t.Fatal("double failure missing")
		}
		raw, err := json.Marshal(state{core.snapshot, mm.posts, mm.refusals})
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := f.Write(raw)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved state
	if err = json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	core.snapshot, mm.posts, mm.refusals = saved.Core, saved.Posts, saved.Preferences
	before := slices.Clone(core.snapshot.Sessions[0].Runs[0].Deliveries)
	poll()
	poll()
	t.Logf("new process, restored audience: old posts=%d resubmitted=%d actions=%v", mm.calls, len(core.attempts), journal.actions)
	a := core.snapshot.Sessions[0].Runs[0].Deliveries
	old := mm.calls
	if len(core.attempts) != 0 {
		t.Fatal("resubmission")
	}
	if fault == "read" {
		if old != 1 || !slices.Equal(journal.actions, []string{"claim", "receipt_verified"}) || len(a) != 1 || a[0].Status != "confirmed" || mm.posts[len(mm.posts)-1].Message != ordinaryAnswer {
			t.Fatal("temporary failure lost or duplicated the answer")
		}
	} else {
		if old != 0 || len(journal.actions) != 0 {
			t.Fatal("old result reopened")
		}
		if len(before) != 1 || before[0].Status != "sending" || before[0].ReplyID != nil || !slices.Equal(a, before) {
			t.Fatal("no durable hold or ambiguous attempt rewritten")
		}
	}
	appendAccessPost(mm, key, strings.Repeat("s", 26), mm.posts[0].UserID, "@orpheus independent", mm.posts[0].CreateAt+65000)
	poll()
	if len(core.attempts) != 1 || len(core.snapshot.Sessions) != 2 {
		t.Fatal("independent input")
	}
	finishOrdinary(core, key)
	s := &core.snapshot.Sessions[1]
	s.Messages[len(s.Messages)-1].Text = "new answer"
	poll()
	poll()
	if mm.calls != old+1 || len(core.attempts) != 1 || mm.posts[len(mm.posts)-1].Message != "new answer" {
		t.Fatal("independent answer")
	}
	t.Logf("fresh admissions=%d fresh posts=%d", len(core.attempts), mm.calls-old)
}
