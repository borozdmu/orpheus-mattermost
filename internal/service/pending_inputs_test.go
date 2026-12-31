package service

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
)

func TestPendingInputs(t *testing.T) {
	for _, mode := range []string{"two", "many", "threads", "duplicate", "other_agent", "other_source", "other_bot", "other_route", "invalid", "missing", "changed", "mode", "counsel", "accepted"} {
		t.Run(mode, func(t *testing.T) {
			e, core, mm, key, w := participantFixture(t, "devkord")
			dir := t.TempDir()
			e.Bot.IsBot = true
			e.Config.WorkflowsDir = dir
			e.Config.Workflows = []config.Workflow{w}
			q := pendingInputs{Source: key.Source, Agent: w.AgentID, Workflow: w.ID, Bot: e.Bot.ID}
			n := 2
			if mode == "many" {
				n = 53
			}
			mm.posts[0].Message = "context only"
			for i := range n {
				id := fmt.Sprintf("%026d", i+1)
				q.Posts = append(q.Posts, pendingPost{key.Channel, key.Root, id})
				appendAccessPost(mm.accessSource, key, id, mm.posts[0].UserID, "@orpheus waiting", int64(i+2000))
			}
			perm := os.FileMode(0440)
			switch mode {
			case "threads":
				q.Posts[1].Root = q.Posts[1].ID
				mm.posts[2].RootID = ""
			case "duplicate":
				q.Posts[1] = q.Posts[0]
			case "other_agent":
				q.Agent = "mark"
			case "other_source":
				q.Source = "other"
			case "other_bot":
				q.Bot = strings.Repeat("z", 26)
			case "other_route":
				q.Workflow = "other"
			case "invalid":
				q.Posts[0].Root = ""
			case "mode":
				perm = 0644
			case "counsel":
				e.Config.Workflows[0].AgentID = "counsel"
				q.Agent = "counsel"
			case "accepted":
				if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.submitted) != 1 {
					t.Fatal("missing initial admission", err)
				}
			}
			raw, err := json.Marshal(q)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv(holdPin, sum(raw))
			if mode == "changed" {
				raw = append(raw, ' ')
			}
			if mode != "missing" {
				if err := os.WriteFile(filepath.Join(dir, startupFile), raw, perm); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				e = restartReader(e)
				mgr := Manager{Config: e.Config, connections: map[config.Endpoint]connection{{}: {runtime: &Runtime{Engine: e}}}}
				err := mgr.startup(t.Context())
				if mode != "many" && mode != "two" && mode != "threads" {
					if mode == "accepted" && len(core.submitted) != 1 {
						t.Fatal("lost prior admission")
					}
					if err == nil || len(e.heldPosts) != 0 || e.released {
						t.Fatal("unsafe startup")
					}
					return
				}
				if err != nil || e.released {
					t.Fatal("hold startup", err)
				}
				err = e.Thread(t.Context(), w, key, mm.channel, true)
				if mode == "threads" && err == nil {
					other := key
					other.Root = q.Posts[1].Root
					err = e.Thread(t.Context(), w, other, mm.channel, true)
				}
				if err != nil || len(core.attempts) != 0 || mm.calls != 0 {
					t.Fatal("held input escaped", err)
				}
				if i, o, u := e.queues(); i != n || o != 0 || u != 0 {
					t.Fatal("lost holds", i, o, u)
				}
				if e.confirmCheckedInput(t.Context(), key, []string{q.Posts[1].ID}, mm.posts) == nil {
					t.Fatal("held input approved")
				}
				mm.posts[1].Message = "@orpheus changed"
			}
			next := strings.Repeat("x", 26)
			appendAccessPost(mm.accessSource, key, next, mm.posts[0].UserID, "@orpheus independent", 9000)
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.submitted) != 1 || core.submitted[0].Envelope.Anchor != next || core.submitted[0].Envelope.AccessProof == nil || len(core.submitted[0].Envelope.TriggerIDs) != 1 {
				t.Fatal("independent admission", err)
			}
			if i, _, _ := e.queues(); i != n {
				t.Fatal("hold lost after admission")
			}
		})
	}
}
