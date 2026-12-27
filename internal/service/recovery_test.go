package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	api "github.com/orpheus-agents/orpheus/client"
)

func TestRecoveryOnDeletedSession(t *testing.T) {
	for _, tc := range []string{"confirmed", "uncertain", "edited", "different-team", "deleted", "wrong-hash", "wrong-answer", "duplicate", "unconfirmed", "policy-off", "access-lost"} {
		t.Run(tc, func(t *testing.T) {
			e, a, mm, key, w := participantFollowUpFor(t, false, "mark")
			r, msg := recordRecoveryAnswer(t, a, mm, key)
			switch tc {
			case "uncertain":
				r.Deliveries[0].Status = "uncertain"
			case "policy-off":
				w.HistoryFilePolicy = nil
			case "unconfirmed":
				r.Deliveries = nil
			case "wrong-hash":
				mm.posts[2].Message = "edited"
			case "duplicate":
				r.Deliveries = append(r.Deliveries, r.Deliveries[0])
			case "wrong-answer":
				msg.Text = "unrelated response"
			case "edited":
				mm.posts[0].Message = "changed"
			case "deleted":
				mm.posts[0].DeleteAt = 3000
			case "different-team":
				mm.channel.TeamID = strings.Repeat("t", 26)
			case "access-lost":
				mm.fail = true
			}
			err := e.Thread(t.Context(), w, key, mm.channel, true)
			if tc == "wrong-hash" || tc == "wrong-answer" {
				if !errors.Is(err, delivery.ErrConflict) || len(a.attempts) != 1 {
					t.Fatalf("expected native receipt conflict: %v", err)
				}
				return
			}
			if tc == "access-lost" {
				if len(a.attempts) != 1 {
					t.Fatal("submitted after denial")
				}
				return
			}
			if err != nil || len(a.attempts) != 2 {
				t.Fatalf("new admission: %v count=%d", err, len(a.attempts))
			}
			next := a.attempts[1]
			if next.Session != "" || strings.Contains(joinedInput(next.Messages), "ORIGINAL_REQUEST_BODY") || strings.Contains(joinedInput(next.Messages), msg.Text) {
				t.Fatal("archive entered model input")
			}
			if tc == "policy-off" && (len(next.Envelope.Request.Files) != 1 || next.Envelope.Request.Files[0].PostID == key.Root) {
				t.Fatal("file outside history policy")
			}
			// Look at the transient hook binding, never at reloaded message metadata.
			if (tc == "confirmed" || tc == "uncertain" || tc == "unconfirmed" || tc == "duplicate") && !strings.Contains(next.Envelope.RecoveryPlan, mm.posts[0].ID) {
				t.Fatal("missing recovery binding")
			}
			if (tc == "uncertain" || tc == "unconfirmed" || tc == "duplicate") && strings.Contains(next.Envelope.RecoveryPlan, mm.posts[2].ID) {
				t.Fatal("unconfirmed result exposed")
			}
			if (tc == "edited" || tc == "deleted" || tc == "different-team") && next.Envelope.RecoveryPlan != "" {
				t.Fatal("history crossed boundary")
			}
			if tc == "confirmed" && !strings.Contains(next.Envelope.RecoveryPlan, mm.posts[2].ID) {
				t.Fatal("no confirmed result")
			}
			meta, _ := json.Marshal(next.Envelope)
			if strings.Contains(string(meta), "recovery_plan") || strings.Contains(next.Envelope.RecoveryPlan, "ORIGINAL_REQUEST_BODY") {
				t.Fatal("private state persisted as metadata")
			}
			var env conversation.Envelope
			if json.Unmarshal(meta, &env) != nil || env.RecoveryPlan != "" {
				t.Fatal("replayed recovery from history")
			}
		})
	}
}

func recordRecoveryAnswer(t *testing.T, a *accessAPI, mm *accessSource, key conversation.Key) (*conversation.Run, *conversation.Message) {
	t.Helper()
	post := &mm.posts[len(mm.posts)-2]
	s := &a.snapshot.Sessions[0]
	s.SandboxState = "deleted"
	r := &s.Runs[0]
	r.AgentStatus = "completed"
	report, _ := json.Marshal(attachments.Output{Schema: 1, Stage: "ready", SourceID: key.Source, BotID: mm.bot, ChannelID: key.Channel, SessionID: s.ID, RunID: r.ID, Files: []attachments.Artifact{}})
	r.Hooks = append(r.Hooks, conversation.Hook{Name: "after_run", Status: "completed", Completeness: "complete", Output: string(report)})
	r.FinalMessageID = uuid.NewString()
	msg := &s.Messages[len(s.Messages)-1]
	msg.ID = r.FinalMessageID
	msg.Text = post.Message
	part := delivery.Parts(key, s.ID, r.ID, msg.ID, msg.Text, a.attempts[0].Envelope.Render, nil)[0]
	raw, _ := json.Marshal(part.Receipt)
	post.Props[delivery.Property] = raw
	id := attachments.ObjectHash([]any{key.Source, key.Workflow, s.ID, r.ID, msg.ID, 0})
	r.Deliveries = []api.DeliveryAttempt{{PartID: id, Part: 0, Parts: 1, Status: "confirmed", AttemptID: uuid.New(), Reason: "receipt_verified", ReplyID: &post.ID}}
	return r, msg
}

// Exercise the native session request and its exact embedded before_run on
// loopback. No real credentials, directory, model or external service.
func TestRecoveryWorkspace(t *testing.T) {
	t.Run("new-agent", func(t *testing.T) { checkRecoveryWorkspace(t, "new-"+uuid.NewString(), true) })
	t.Run("journal", func(t *testing.T) { checkRecoveryWorkspace(t, "mark", true) })
}
func checkRecoveryWorkspace(t *testing.T, agent string, confirmed bool) {
	t.Helper()
	var mm *accessSource
	var scenario atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode := scenario.Load().(string)
		p := strings.TrimPrefix(r.URL.Path, "/api/v4/")
		out := json.NewEncoder(w)
		ch := mm.channel.ID
		switch p {
		case "users/me":
			_ = out.Encode(map[string]string{"id": mm.bot})
		case "channels/" + ch:
			_ = out.Encode(mm.channel)
		case "channels/" + ch + "/stats":
			_ = out.Encode(map[string]int{"member_count": len(mm.audience)})
		case "channels/" + ch + "/members":
			var members []map[string]string
			for _, id := range mm.audience {
				if mode == "changed" && id != mm.bot {
					id = strings.Repeat("x", 26)
				}
				members = append(members, map[string]string{"user_id": id, "channel_id": ch})
			}
			_ = out.Encode(members)
		default:
			for _, post := range mm.posts {
				switch p {
				case "posts/" + post.ID:
					if mode == "denied" && post.ID == mm.posts[1].ID || mode == "result-denied" && post.ID == mm.posts[3].ID {
						w.WriteHeader(403)
						return
					}
					if mode == "changed-author" && post.ID == mm.posts[1].ID {
						post.UserID = strings.Repeat("x", 26)
					}
					if mode == "changed-anchor" && post.ID == mm.posts[len(mm.posts)-1].ID {
						post.UserID = strings.Repeat("x", 26)
					}
					if mode == "other-thread" && post.ID == mm.posts[1].ID {
						post.RootID = strings.Repeat("v", 26)
					}
					_ = out.Encode(post)
					return
				case "posts/" + post.ID + "/files/info":
					info, _ := mm.fakeSource.Files(r.Context(), post.ID)
					if mode == "file-denied" && post.ID == mm.posts[0].ID {
						w.WriteHeader(403)
						return
					}
					if mode == "ambiguous-file" && post.ID == mm.posts[0].ID {
						info = append(info, info...)
					}
					_ = out.Encode(info)
					return
				}
				for _, id := range post.FileIDs {
					if p == "files/"+id {
						_, _ = w.Write([]byte("abc"))
						return
					}
				}
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	e, a, mm, key, w := participantFollowUpAt(t, false, agent, srv.URL, true)
	recordRecoveryAnswer(t, a, mm, key)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(a.attempts) != 2 {
		t.Fatalf("admission %v", err)
	}
	p := a.attempts[1]
	if p.Envelope.RecoveryPlan == "" {
		t.Fatalf("missing plan, original triggers=%d messages=%d", len(a.attempts[0].Envelope.TriggerIDs), len(a.attempts[0].Messages))
	}
	outgoing := make(chan api.CreateSession, 1)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body api.CreateSession
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		outgoing <- body
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(api.Accepted{SessionID: uuid.New(), RunID: uuid.New(), MessageID: uuid.New()})
	}))
	defer core.Close()
	cfg := e.Config
	cfg.Orpheus.BaseURL = core.URL
	c, err := orpheus.New(cfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Submit(t.Context(), p.Workflow, p.Envelope, p.Messages, p.Session, p.Run, p.Predecessor); err != nil {
		t.Fatal(err)
	}
	body := <-outgoing
	if body.Env == nil || (*body.Env)["MM_RECOVERY_PLAN"] == "" {
		t.Fatal("hook binding missing")
	}
	messages, _ := json.Marshal(body.Messages)
	for _, text := range []string{"ORIGINAL_REQUEST_BODY", "clarify: budget", "Private prior answer"} {
		if strings.Contains(string(messages), text) {
			t.Fatalf("old data %s in %s", text, joinedInput(p.Messages))
		}
	}
	tests := []string{"ready", "changed", "denied", "other-thread", "ambiguous-file", "file-denied", "expired", "changed-author", "changed-anchor"}
	if confirmed {
		tests = append(tests, "result-denied")
	}
	for _, test := range tests {
		t.Run(test, func(t *testing.T) {
			scenario.Store(test)
			work := t.TempDir()
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", *body.Configuration.Hooks.BeforeRun)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "ORPHEUS_WORKSPACE_PATH=" + work, "ORPHEUS_RUN_ID=" + uuid.NewString(), w.Mattermost.TokenEnv + "=fake"}
			for k, v := range *body.Env {
				if test == "expired" && k == "MM_RECOVERY_PLAN" {
					var data map[string]any
					_ = json.Unmarshal([]byte(v), &data)
					data["observed"] = 1
					raw, _ := json.Marshal(data)
					v = string(raw)
				}
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("hook %v %s", err, output)
			}
			raw, err := os.ReadFile(filepath.Join(work, ".orpheus/mattermost/current-run.json"))
			if err != nil {
				t.Fatal(err)
			}
			var current struct{ Recovery map[string]any }
			if err = json.Unmarshal(raw, &current); err != nil {
				t.Fatal(err)
			}
			state := current.Recovery
			missingFile := test == "ambiguous-file" || test == "file-denied"
			if test != "ready" && !missingFile {
				for _, input := range p.Envelope.Request.Files {
					if input.PostID == key.Root {
						if _, statErr := os.Stat(filepath.Join(work, input.Path)); !os.IsNotExist(statErr) {
							t.Fatal("old file copied on denial")
						}
					}
				}
				if state != nil {
					t.Fatal("revoked source used")
				}
				return
			}
			if state == nil {
				t.Fatalf("no state: %s", output)
			}
			if state["version"] != float64(1) || state["request_id"] != a.attempts[0].Envelope.AccessContext.InvocationID.String() || state["conversation_id"] != key.External() {
				t.Fatal("wrong task")
			}
			if strings.Contains(string(raw), mm.posts[3].ID) != confirmed {
				t.Fatal("delivery journal eligibility mismatch")
			}
			for _, text := range []string{"ORIGINAL_REQUEST_BODY", "clarify: budget"} {
				if !strings.Contains(string(raw), text) {
					t.Fatalf("missing %s", text)
				}
			}
			if strings.Contains(string(raw), "Private prior answer") || strings.Contains(string(raw), "side comment") {
				t.Fatal("unapproved context")
			}
			if missingFile {
				if state["state"] != "unknown" || state["next_step"] != "reconcile" || strings.Contains(string(raw), "input/files/") {
					t.Fatal("unverified file admitted")
				}
			} else if !strings.Contains(string(raw), attachments.Hash([]byte("abc"))) || confirmed && (state["state"] != "confirmed" || state["next_step"] != "reuse") || !confirmed && (state["state"] != "unknown" || state["next_step"] != "reconcile") {
				t.Fatalf("missing verified file: %s %s", raw, output)
			}
		})
	}
}

func TestOrdinaryParticipantReply(t *testing.T) {
	e, api, mm, key, w := participantFollowUpFor(t, false, "atlas")
	e.Config.Workflows[0] = w
	env := api.attempts[0].Envelope
	a, err := e.signedThreadInput(w, key, env)
	if err != nil || !a.DeliveryJournal || a.RetainsPermissions() || a.MattermostTeamID != mm.channel.TeamID {
		t.Fatal("ordinary assignment", err)
	}
	output := func() error { return e.beforeParticipantReply(t.Context(), w, key, env) }
	if err := output(); err != nil {
		t.Fatal("current readers", err)
	}
	team := mm.channel.TeamID
	mm.channel.TeamID = strings.Repeat("b", 26)
	if output() == nil {
		t.Fatal("changed team")
	}
	mm.channel.TeamID = team
	mm.fail = true
	if output() == nil {
		t.Fatal("unconfirmed roster")
	}
	mm.fail = false
	mm.audience = append(mm.audience, strings.Repeat("z", 26))
	if output() == nil {
		t.Fatal("new reader")
	}
	mm.audience = mm.audience[:len(mm.audience)-1]
	if err := output(); err != nil {
		t.Fatal("restored roster", err)
	}
	original := env.AccessContext
	for _, legacy := range []bool{false, true} {
		ac, task := *original, a
		if legacy {
			task.DeliveryJournal = false
		} else {
			ac.ContextObservedAt = time.Now().Add(-21 * time.Minute)
			task.Confirmation.ObservedAt = ac.ContextObservedAt
		}
		if err := task.Seal(os.Getenv("ORPHEUS_AUDIENCE_SECRET")); err != nil {
			t.Fatal(err)
		}
		wire, err := json.Marshal(task)
		if err != nil {
			t.Fatal(err)
		}
		ac.Assignment = new(json.RawMessage(wire))
		env.AccessContext = &ac
		if _, err := e.signedThreadInput(w, key, env); err != nil {
			t.Fatal("expected historical evidence", err)
		}
		if output() == nil {
			t.Fatal("expired or legacy assignment authorized a new reply")
		}
	}
	env.AccessContext = original
	key.Root = strings.Repeat("h", 26)
	if output() == nil {
		t.Fatal("wrong thread")
	}
}
