package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
)

func heldBoot(t *testing.T, b *bench1046, dir string) {
	t.Helper()
	b.e.Config.WorkflowsDir = dir
	mgr := Manager{Config: b.e.Config, Logger: slog.New(slog.DiscardHandler), connections: map[config.Endpoint]connection{{}: {runtime: &Runtime{Engine: b.e}}}}
	if err := mgr.startup(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyHold91(t *testing.T) {
	for _, mode := range []string{"independent", "hidden", "hidden_during_next", "key", "changed_root", "denied", "roster", "lost", "cancelled_access", "historical", "same_count", "changed_channel", "files", "duplicate", "reply_ack", "unchanged", "new_denied", "unavailable", "same_author", "wrong_source"} {
		t.Run(mode, func(t *testing.T) {
			b := benchFor1046(t)
			m := instrument1046(t, b)
			originalSecret := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
			dir := t.TempDir()
			saveStartup(t, dir, request{Phase: "held", Posts: b.q.Posts, Operation: sum([]byte("fiction")), Nonce: strings.Repeat("a", 64)})
			heldBoot(t, b, dir)
			if mode != "unchanged" {
				m.posts[2].Message += " changed after #90"
				if mode != "files" {
					m.posts[2].FileIDs = nil
				}
			}
			p := m.posts[2]
			old := b.k
			switch mode {
			case "hidden":
				m.posts = m.posts[:2]
			case "duplicate":
				m.posts = append(m.posts, p)
			case "wrong_source":
				b.k.Source = strings.Repeat("a", 32)
			case "changed_channel":
				b.k.Channel = strings.Repeat("d", 26)
				m.posts[2].ChannelID = b.k.Channel
				m.channel.ID = b.k.Channel
				b.w.IncludeIDs = []string{b.k.Channel}
			case "changed_root":
				b.k.Root = strings.Repeat("j", 26)
				m.posts[2].RootID = b.k.Root
			case "historical":
				b.k.Workflow, b.w.ID = "counsel-legal", "counsel-legal"
			case "key":
				t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("w", 32))
			case "denied":
				b.roster.denied = true
			}
			_ = b.poll(t)
			check := func(stage string, n int) {
				t.Helper()
				i, o, u := b.e.queues()
				t.Logf("%s pending=%d outgoing=%d attempts=%d accepted=%d replies=%d", stage, i, o, len(b.c.attempts), len(b.c.submitted), m.calls)
				if len(b.c.attempts) != n || len(b.c.submitted) != n || m.writes != 0 || m.downloads != 0 || len(m.prefs) != 0 {
					t.Fatal("unapproved admission, receipt or file read")
				}
				if i != 1 || u != 0 || o != 0 {
					t.Errorf("%s lost held input or uncertain admission", stage)
				}
			}
			check("before", 0)
			if mode == "changed_root" && b.e.confirmCheckedInput(t.Context(), b.k, []string{b.orig.ID}, m.posts) == nil {
				t.Fatal("final admission guard allowed held input")
			}
			if mode == "hidden" {
				m.posts = append(m.posts, p)
			}
			if mode == "wrong_source" {
				b.k = old
			}
			if mode == "changed_channel" {
				b.k = old
				m.posts[2].ChannelID = old.Channel
				m.channel.ID = old.Channel
				b.w.IncludeIDs = []string{old.Channel}
			}
			if mode == "changed_root" {
				b.k = old
				m.posts[2].RootID = ""
			}
			if mode == "historical" {
				b.k, b.w.ID = old, old.Workflow
			}
			if mode == "key" {
				t.Setenv("ORPHEUS_AUDIENCE_SECRET", originalSecret)
			}
			b.roster.denied = false
			if mode == "hidden_during_next" {
				m.posts = m.posts[:2]
			}
			b.next()
			if mode == "same_author" {
				m.posts[len(m.posts)-1].UserID = author86
			}
			if mode == "new_denied" || mode == "unavailable" {
				b.roster.denied = mode == "new_denied"
				m.fail = mode == "unavailable"
				_ = b.poll(t)
				if i, _, _ := b.e.queues(); i != 2 || len(b.c.attempts) != 0 || m.calls != 0 || (b.roster.denied && b.roster.checks == 0) {
					t.Fatalf("new question admitted or dropped: %d", i)
				}
				b.roster.denied = false
				m.fail = false
				b.e = restartReader(b.e)
				heldBoot(t, b, dir)
			}
			b.c.lost = mode == "lost"
			_ = b.poll(t)
			b.assertNext(t, false)
			if len(b.c.submitted[0].Envelope.WaitingMentions) > 0 || slices.Contains(b.c.submitted[0].Envelope.ContextIDs, b.orig.ID) {
				t.Fatal("unverified old input attached")
			}
			if mode == "lost" {
				b.e = restartReader(b.e)
				heldBoot(t, b, dir)
				_ = b.poll(t)
			}
			check("after_submit", 1)
			finishOrdinary(b.c, b.k)
			s := &b.c.snapshot.Sessions[0]
			s.Runs[0].Hooks = append(s.Runs[0].Hooks, conversation.Hook{Name: "after_run", Status: "completed", Completeness: "complete"})
			audience := slices.Clone(m.audience)
			secret := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
			switch mode {
			case "same_count":
				for i, id := range m.audience {
					if id == author86 {
						m.audience[i] = extra86
					}
				}
				if len(m.audience) != len(audience) || slices.Contains(m.audience, author86) || !slices.Contains(m.audience, extra86) {
					t.Fatal("bad replacement fixture")
				}
			case "reply_ack":
				m.loseReply = true
			case "roster":
				m.audience = slices.DeleteFunc(m.audience, func(s string) bool { return s == author86 })
			case "cancelled_access":
				b.roster.denied = true
			case "key":
				t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("z", 32))
			}
			_ = b.poll(t)
			want := 1
			if mode == "cancelled_access" || mode == "roster" || mode == "same_count" {
				want = 0
				if !delivery.AudienceRevoked(s.Runs[0].Deliveries) {
					t.Error("revocation not recorded")
				}
			}
			if mode == "reply_ack" && (m.loseReply || m.calls != 1 || len(s.Runs[0].Deliveries) != 1 || s.Runs[0].Deliveries[0].Status != "uncertain") {
				t.Fatal("missing uncertain delivery")
			}
			if mode == "key" && m.calls != 0 {
				t.Fatal("temporary verification failure ignored")
			}
			if mode == "hidden_during_next" {
				m.posts = append(m.posts, p)
			}
			m.audience = audience
			b.roster.denied = false
			t.Setenv("ORPHEUS_AUDIENCE_SECRET", secret)
			b.e = restartReader(b.e)
			heldBoot(t, b, dir)
			_ = b.poll(t)
			saved, _ := json.Marshal(b.c.snapshot)
			for range 2 {
				b.e = restartReader(b.e)
				heldBoot(t, b, dir)
				_ = b.poll(t)
			}
			after, _ := json.Marshal(b.c.snapshot)
			check("restored", 1)
			if want == 1 {
				if len(s.Runs[0].Deliveries) != 1 || s.Runs[0].Deliveries[0].ReplyID == nil {
					t.Fatal("missing delivery receipt")
				}
				reply, err := m.Post(t.Context(), *s.Runs[0].Deliveries[0].ReplyID)
				if err != nil || reply.Message != ordinaryAnswer || reply.RootID != old.Root || reply.ChannelID != old.Channel {
					t.Fatal("wrong result or thread")
				}
			}
			if string(after) != string(saved) || m.calls != want || len(s.Runs) != 1 || len(s.Runs[0].Deliveries) != 1 || (want == 1 && s.Runs[0].Deliveries[0].Status != "confirmed") {
				t.Fatalf("history or delivery changed, replies=%d records=%d", m.calls, len(s.Runs[0].Deliveries))
			}
		})
	}
}

func TestLegacyHoldStartup91(t *testing.T) {
	for _, mode := range []string{"valid", "no_posts", "wrong_second", "wrong_first", "wrong_bot", "wrong_minute", "nonce", "operation", "history", "released_with_posts", "partial", "order", "wrong_channel"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			var out bytes.Buffer
			mgr, f := startupFixture(t, dir, mode, &out)
			q := f.s.req
			q.Phase = "held"
			q.Operation = sum([]byte("fiction"))
			q.Nonce = sum([]byte("previous boot"))
			other := strings.Repeat("z", 26)
			switch mode {
			case "no_posts":
				q.Posts = nil
			case "wrong_second":
				q.Posts[1].ID, q.Posts[1].Root = other, other
			case "wrong_first":
				q.Posts[0].ID = other
			case "wrong_channel":
				q.Posts[0].Channel, q.Posts[1].Channel = other, other
			case "wrong_bot":
				q.Posts[0].Bot, q.Posts[1].Bot = other, other
			case "wrong_minute":
				q.Posts[1].Minute++
			case "nonce":
				q.Nonce = "invalid"
			case "operation":
				q.Operation = "invalid"
			case "released_with_posts":
				q.Phase = "released"
			case "partial":
				q.Posts = q.Posts[1:]
			case "order":
				slices.Reverse(q.Posts)
			}
			saveStartup(t, dir, q)
			err := mgr.Init(t.Context())
			if f.core != 0 || f.mm != 2 || f.inputReads != 0 {
				t.Fatal("unexpected startup side effect")
			}
			if mode != "valid" {
				if !errors.Is(err, errPairUnproved) || out.Len() != 0 {
					t.Fatalf("invalid hold accepted: %v", err)
				}
				return
			}
			raw, _ := json.Marshal(q)
			var event map[string]any
			if err != nil || json.Unmarshal(out.Bytes(), &event) != nil || event["binding"] != sum(raw) || event["operation"] != q.Operation || event["result"] != "held" || len(event) != 6 {
				t.Fatalf("missing held confirmation %v", err)
			}
			for _, c := range mgr.connections {
				i, o, u := c.runtime.Engine.queues()
				if i != 1 || o != 0 || u != 0 {
					t.Fatal("missing hold before discovery")
				}
			}
			verifyReleasedReplay(t, t.Context(), mgr, f)
		})
	}
}

// Simulate preexisting Core history. No replay is used to establish a hold.
func TestLegacyHoldHistory91(t *testing.T) {
	for _, mode := range []string{"first_confirmed", "held_already_accepted", "held_batched"} {
		t.Run(mode, func(t *testing.T) {
			b := benchFor1046(t)
			m := instrument1046(t, b)
			if mode == "first_confirmed" {
				b.k.Root = b.q.Posts[0].Root
			}
			m.posts[2].FileIDs = nil
			if err := b.poll(t); err != nil || len(b.c.attempts) != 1 || len(b.c.submitted) != 1 {
				t.Fatalf("fixture admission: %v", err)
			}
			finishOrdinary(b.c, b.k)
			s := &b.c.snapshot.Sessions[0]
			s.Runs[0].Hooks = append(s.Runs[0].Hooks, conversation.Hook{Name: "after_run", Status: "completed", Completeness: "complete"})
			if mode == "first_confirmed" {
				if err := b.poll(t); err != nil || m.calls != 1 || len(s.Runs[0].Deliveries) != 1 || s.Runs[0].Deliveries[0].Status != "confirmed" {
					t.Fatalf("fixture delivery: %v", err)
				}
			} else if mode == "held_batched" {
				env := b.c.submitted[0].Envelope
				env.Anchor = strings.Repeat("x", 26)
				env.TriggerIDs = []string{env.Anchor, b.orig.ID}
				s.Messages[0].Metadata = testMetadata(env)
			}
			before, _ := json.Marshal(b.c.snapshot)
			dir := t.TempDir()
			saveStartup(t, dir, request{Phase: "held", Posts: b.q.Posts, Operation: sum([]byte("fiction")), Nonce: strings.Repeat("a", 64)})
			for range 2 {
				b.e = restartReader(b.e)
				heldBoot(t, b, dir)
				err := b.poll(t)
				if mode == "first_confirmed" {
					if err != nil || m.calls != 1 {
						t.Fatalf("confirmed history changed: %v", err)
					}
				} else if !errors.Is(err, errPairUnproved) || m.calls != 0 {
					t.Fatalf("conflicting acceptance: %v", err)
				}
				after, _ := json.Marshal(b.c.snapshot)
				if string(before) != string(after) || len(b.c.attempts) != 1 || m.writes != 0 {
					t.Fatal("repeat or mutated history")
				}
			}
		})
	}
}

// Use the existing configuration reload path. No second startup or new check.
func TestLegacyHoldDraining91(t *testing.T) {
	b := benchFor1046(t)
	m := instrument1046(t, b)
	dir := t.TempDir()
	saveStartup(t, dir, request{Phase: "held", Posts: b.q.Posts, Operation: sum([]byte("fiction")), Nonce: strings.Repeat("a", 64)})
	b.e.Config.WorkflowsDir = dir
	open := b.e.Config
	paused := open
	paused.Workflows = slices.Clone(open.Workflows)
	paused.Workflows[0].Draining = true
	b.e.Config = paused
	reload := make(chan config.Config, 1)
	mgr := Manager{Config: paused, Logger: slog.New(slog.DiscardHandler), connections: map[config.Endpoint]connection{}}
	for ep := range paused.Groups() {
		mgr.connections[ep] = connection{runtime: &Runtime{Engine: b.e}, reload: reload}
	}
	if err := mgr.startup(t.Context()); err != nil {
		t.Fatal("cannot verify hold with admission paused", err)
	}
	if i, o, u := b.e.queues(); i != 1 || o != 0 || u != 0 {
		t.Fatal("missing hold before first scan")
	}
	if stage := mgr.checkPair(t.Context(), b.e, b.q); stage != "workflow" {
		t.Fatal("normal check allowed during pause", stage)
	}
	m.posts[2].Message += " changed"
	b.next()
	b.w.Draining = true
	if err := b.poll(t); err != nil || len(b.c.attempts) != 0 || m.calls != 0 || m.downloads != 0 {
		t.Fatalf("admission during pause: %v", err)
	}
	if err := mgr.reload(open); err != nil || len(reload) != 1 {
		t.Fatalf("cannot reload: %v", err)
	}
	updated := <-reload
	if !reloadCompatible(paused, updated) || len(updated.Workflows) != 1 || updated.Workflows[0].Draining {
		t.Fatal("incompatible workflow")
	}
	var err error
	b.w, err = updated.Workflows[0].ForChat(b.k.Channel)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.poll(t); err != nil {
		t.Fatal(err)
	}
	b.assertNext(t, false)
	if i, o, u := b.e.queues(); i != 1 || o != 0 || u != 0 || m.downloads != 0 || m.writes != 0 {
		t.Fatal("lost hold on reload")
	}
}
