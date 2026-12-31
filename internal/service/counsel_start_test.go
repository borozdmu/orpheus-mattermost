package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
)

type sample struct {
	me, author    mattermost.User
	ch            mattermost.Channel
	posts, replay []mattermost.Post
	req           request
	cfg           config.Config
}

func startup86Fixture() *sample {
	id := func(c string) string { return strings.Repeat(c, 26) }
	s := &sample{me: mattermost.User{ID: id("b"), IsBot: true, Username: "counsel"}, author: mattermost.User{ID: id("u")}, ch: mattermost.Channel{ID: id("c"), Type: "P", Shared: mattermost.LocalChannel}}
	s.cfg.Workflows = []config.Workflow{{ID: "counsel-mattermost-participants", AgentID: "counsel", ParticipantRouting: true, PrivateChannels: true, Access: &config.Access{BotID: s.me.ID}, StartOnMention: new(true)}}
	s.posts = []mattermost.Post{{ID: id("r"), ChannelID: s.ch.ID, UserID: s.author.ID, Message: "earlier"}}
	for n, stamp := range []int64{29974248, 29974253} {
		p := mattermost.Post{ID: id([]string{"m", "q"}[n]), UserID: s.author.ID, ChannelID: s.ch.ID, Message: "@counsel question", CreateAt: stamp * 60000}
		if n == 0 {
			p.RootID = id("r")
		}
		s.posts = append(s.posts, p)
		s.req.Posts = append(s.req.Posts, reference{s.me.ID, s.ch.ID, p.Root(), p.ID, stamp})
	}
	s.replay = append([]mattermost.Post(nil), s.posts...)
	return s
}

type offline struct {
	dir        string
	inputReads int
	s          *sample
	mm, core   int
	mode       string
	sessions   int
}

func (o *offline) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != "GET" || r.Body != nil {
		panic("unexpected write")
	}
	s := o.s
	var value any
	switch {
	case r.URL.Host == "core.invalid" && r.URL.Path == "/api/v1/sessions" && strings.HasPrefix(r.URL.Query().Get("namespace"), "mattermost/"):
		o.core++
		q := r.URL.Query()
		if q.Get("external_key") == "" && o.mode != "released" {
			return nil, errPairUnproved
		}
		value = map[string]any{"items": []any{}}
		if o.mode == "denied" {
			return nil, errPairUnproved
		}
		if o.mode == "partial" {
			value = map[string]any{}
		}
		if q.Get("namespace") == "mattermost/counsel-ordinary" && strings.HasSuffix(q.Get("external_key"), s.posts[1].Root()) && (o.mode == "missingInput" || o.mode == "prior" || o.mode == "foreign" || o.mode == "running" || o.mode == "accepted" || o.mode == "partialRuns" || o.mode == "partialHistory") {
			ext := q.Get("external_key")
			if o.mode == "foreign" {
				ext += "changed"
			}
			value = map[string]any{"items": []any{map[string]any{"namespace": q.Get("namespace"), "external_key": ext, "id": sid}}}
		}
	case r.URL.Host == "core.invalid" && r.URL.Path == "/api/v1/sessions/"+sid+"/runs":
		o.sessions++
		status := "completed"
		if o.mode == "running" {
			status = "running"
		}
		value = map[string]any{"items": []any{map[string]any{"id": rid, "session_id": sid, "status": status}}}
		if o.mode == "prior" {
			value = map[string]any{"items": []any{}}
		}
	case r.URL.Host == "core.invalid" && r.URL.Path == "/api/v1/sessions/"+sid+"/history":
		o.sessions++
		value = map[string]any{"items": []any{}}
		if o.mode == "accepted" {
			value = map[string]any{"items": []any{map[string]any{"type": "message", "message": map[string]any{"role": "user", "id": sid, "run_id": rid, "external_key": "mm:v1:occupied"}}}}
		}
	case r.URL.Host == "mm.invalid":
		o.mm++
		if o.core == 10 && r.URL.Path == "/api/v4/users/me" {
			switch o.mode {
			case "changed":
				s.posts[2].Message = "@counsel replaced"
			case "fileOrder":
				ids := s.posts[1].FileIDs
				ids[0], ids[1] = ids[1], ids[0]
			case "fileDropped":
				s.posts[2].FileIDs = nil
			}
		}
		path := strings.TrimPrefix(r.URL.Path, "/api/v4")
		switch path {
		case "/config/client":
			value = map[string]string{"MaxPostSize": "4000"}
		case "/users/me/channels":
			if o.mode != "released" {
				panic("discovery before release")
			}
			value = []mattermost.Channel{s.ch}
		case "/channels/" + s.ch.ID + "/posts":
			if o.mode != "released" {
				panic("replay before release")
			}
			page := mattermost.PostList{Posts: map[string]mattermost.Post{}}
			for _, p := range s.posts[1:] {
				page.Posts[p.ID] = p
				page.Order = append(page.Order, p.ID)
			}
			value = page
		case "/users/me":
			value = s.me
		case "/channels/" + s.ch.ID:
			value = s.ch
		default:
			if strings.HasPrefix(path, "/users/"+s.me.ID+"/preferences/in1_") {
				q, err := readStartup(o.dir)
				if err != nil || q.Phase != "released" || o.core != 20 {
					panic("input preference read before release")
				}
				// A failed read must never trigger a write or block discovery.
				o.inputReads++
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			if strings.HasPrefix(path, "/users/"+s.me.ID+"/preferences/deny_") {
				value = []any{}
				if o.mode == "preference" {
					value = []any{map[string]string{"name": "incomplete"}}
				}
				break
			}
			page := mattermost.PostList{Posts: map[string]mattermost.Post{}}
			for _, p := range s.posts {
				if path == "/posts/"+p.ID {
					value = p
					if o.mode == "reroute" && p.ID == s.posts[0].ID {
						p.RootID = strings.Repeat("x", 26)
						value = p
					}
					break
				}
				if path == "/posts/"+p.Root()+"/thread" {
					if o.mode == "fileThread" && p.ID == s.posts[1].ID {
						p.FileIDs = []string{strings.Repeat("v", 26)}
					}
					page.Posts[p.ID] = p
					page.Order = append(page.Order, p.ID)
					value = page
				}
			}
		}
	}
	if (o.mode == "partialRuns" && strings.HasSuffix(r.URL.Path, "/runs")) || (o.mode == "partialHistory" && strings.HasSuffix(r.URL.Path, "/history")) {
		value = map[string]any{}
	}
	if value == nil {
		panic("unexpected read")
	}
	b, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(b))}, nil
}

const testWorkflow = `---
id: counsel-mattermost-participants
revision: "1"
reconcile_from: "2026-09-23T00:00:00Z"
profile: default
sandbox_template: example
mattermost:
  base_url: https://mm.invalid
  token_env: EXAMPLE_BOT
agent_id: counsel
participant_routing: true
history_namespaces: [counsel-personal, counsel-legal, counsel-test, counsel-ordinary]
services: [kord]
link_expansion: {enabled: false}
start_on_mention: true
private_channels: true
direct_messages: true
draining: false
access_context:
  namespace: mattermost:counsel
  bot_id: bbbbbbbbbbbbbbbbbbbbbbbbbb
  verify_account_cards: true
  scope_context: {agent_id: counsel, policy_space_id: members}
  identity_projection: {actor_field: actor_user_id, audience_field: reader_user_ids}
---
Example only
`

const sid = "12000000-0000-4000-8000-000000000001"
const rid = "12000000-0000-4000-8000-000000000002"

func testPin() string {
	scope := pairScope{{"ecda88d6de52fab3", "464319239ab627d9", "94207b082f93f1ac"}, {"ecda88d6de52fab3", "ba8bb7f1aacd9631", "ba8bb7f1aacd9631"}}
	b, _ := json.Marshal(scope)
	return sum(b)
}

// Only the test executable can enter this bridge. All transports are synthetic.
func startupFixture(t *testing.T, dir, mode string, out io.Writer) (*Manager, *offline) {
	t.Helper()
	t.Setenv("WORKFLOWS_DIR", dir)
	t.Setenv("ORPHEUS_BASE_URL", "https://core.invalid")
	t.Setenv("EXAMPLE_BOT", "synthetic")
	t.Setenv("AGENTBOX_API_KEY", "")
	t.Setenv("TRANSCRIPTION_URL", "")
	workflow := testWorkflow
	if mode == "history" {
		workflow = strings.ReplaceAll(workflow, ", counsel-test", "")
	}
	path := filepath.Join(dir, "participant.md")
	if os.Getenv("PAIR_FIXTURE_DIR") == dir {
		existing, err := os.ReadFile(path)
		if err != nil || string(existing) != workflow {
			t.Fatal("not a synthetic profile")
		}
	} else if err := os.WriteFile(path, []byte(workflow), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("a", 32))
	fake := &offline{s: startup86Fixture(), mode: mode, dir: dir}
	if mode == "deleted" {
		fake.s.posts[2].DeleteAt = 1
	}
	if mode == "edited" {
		fake.s.posts[1].EditAt = 1
	}
	if mode == "time" {
		fake.s.posts[1].CreateAt += 60000
	}
	if mode == "mention" {
		fake.s.posts[2].Message = "passive"
	}
	if strings.HasPrefix(mode, "file") {
		p, q := &fake.s.posts[1], &fake.s.posts[2]
		p.FileIDs = []string{strings.Repeat("f", 26), strings.Repeat("g", 26)}
		q.FileIDs = []string{strings.Repeat("h", 26)}
		switch mode {
		case "fileInvalid":
			p.FileIDs[0] = "invalid"
		case "fileDuplicate":
			p.FileIDs[1] = p.FileIDs[0]
		case "fileReused":
			q.FileIDs[0] = p.FileIDs[0]
		case "fileEdited":
			p.EditAt = 1
		case "fileOther":
			p.UserID = fake.s.me.ID
		case "fileNoText":
			p.Message = ""
		case "fileForwarded", "fileWebhook", "fileBot", "fileAttachments", "fileDelivery":
			key := map[string]string{"fileForwarded": "forwarded_post", "fileWebhook": "from_webhook",
				"fileBot": "from_bot", "fileAttachments": "attachments", "fileDelivery": "orpheus_delivery"}[mode]
			p.Props = map[string]json.RawMessage{key: json.RawMessage("true")}
		}
	}
	prev, pin := http.DefaultTransport, startupPin
	http.DefaultTransport = fake
	startupPin = testPin()
	t.Cleanup(func() { http.DefaultTransport = prev; startupPin = pin })
	api, err := orpheus.New(cfg, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	return &Manager{Config: cfg, API: api, Logger: slog.New(slog.NewJSONHandler(out, nil))}, fake
}

func TestStartupBridge(t *testing.T) {
	dir := os.Getenv("PAIR_FIXTURE_DIR")
	if dir == "" {
		t.Skip("offline operator integration")
	}
	m, fake := startupFixture(t, dir, os.Getenv("PAIR_FIXTURE_CASE"), os.Stdout)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	if err := m.Init(ctx); err != nil {
		cancel()
		os.Exit(3)
	}
	defer cancel()
	if fake.core != 20 {
		t.Fatal("missing validation")
	}
	verifyReleasedReplay(t, ctx, m, fake)
}

func verifyReleasedReplay(t *testing.T, ctx context.Context, m *Manager, fake *offline) {
	t.Helper()
	// After release only: ordinary replay, with synthetic channels, no workers.
	// Two discovery passes must retain one job per original thread.
	fake.mode = "released"
	for _, conn := range m.connections {
		r := conn.runtime
		quiet := slog.New(slog.DiscardHandler)
		r.Logger = quiet
		r.Engine.logger = quiet
		r.cfg = r.Engine.Config
		r.jobs = map[conversation.Key]*scheduled{}
		r.scanned = map[string]time.Time{}
		r.discovered = map[string]time.Time{}
		r.digests = map[conversation.Key]string{}
		r.unknown = map[conversation.Key]bool{}
		if err := r.indexHistory(ctx); err != nil {
			t.Fatal("history")
		}
		for range 2 {
			r.scanned[fake.s.ch.ID] = time.Time{}
			r.scan(ctx, r.cfg, nil, r.epoch)
			if !r.ready.Load() || len(r.jobs) != 2 || r.sequence != 2 {
				t.Fatal("lost or duplicated source")
			}
			for _, post := range fake.s.posts[1:] {
				key := conversation.Key{Source: r.Engine.SourceID, Workflow: r.cfg.Workflows[0].ID, Channel: post.ChannelID, Root: post.Root()}
				job := r.jobs[key]
				if job == nil || job.Working || len(job.traceIDs) != 1 || job.traceIDs[0] != post.ID {
					t.Fatal("wrong job")
				}
			}
		}
	}
}

func saveStartup(t *testing.T, dir string, q request) {
	t.Helper()
	path := filepath.Join(dir, startupFile)
	raw, _ := json.Marshal(q)
	if err := os.WriteFile(path+".tmp", raw, 0440); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path+".tmp", 0440); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

func TestClosedStartup(t *testing.T) {
	// Only the existing refusal record may gain a fixed stage. No source
	// references, post data or transport error strings may reach the log.
	failures := map[string]string{
		"history": "history_namespaces", "reroute": "thread_read",
		"scope": "pair_pin", "third": "pair_pin", "edited": "post_edited",
		"deleted": "post_deleted", "time": "post_time", "mention": "post_no_trigger",
		"changed": "pair_changed", "denied": "core_snapshot", "partial": "core_page",
		"partialRuns": "core_page", "partialHistory": "core_page", "foreign": "core_session",
		"accepted": "core_input", "running": "run_contract", "missingInput": "run_contract",
		"preference": "receipt_read", "public": "channel_open", "notbot": "bot_identity",
		"fileThread": "thread_mismatch", "fileOrder": "pair_changed", "fileDropped": "pair_changed",
		"fileInvalid": "post_files", "fileDuplicate": "post_files", "fileReused": "post_files",
		"fileEdited": "post_edited", "fileOther": "post_own", "fileNoText": "post_no_trigger",
		"fileForwarded": "post_type", "fileBot": "post_type", "fileDelivery": "post_type",
		"fileWebhook": "post_webhook", "fileAttachments": "post_attachments",
	}
	for _, mode := range []string{"ok", "prior", "missingInput", "reroute", "missing", "reboot", "consumed", "badboot", "scope", "third", "edited", "deleted", "time", "mention", "changed", "denied", "partial", "partialRuns", "partialHistory", "foreign", "running", "accepted", "preference", "history", "cancel", "early", "stale", "public", "notbot",
		"files", "fileThread", "fileOrder", "fileDropped", "fileInvalid", "fileDuplicate", "fileReused",
		"fileEdited", "fileOther", "fileNoText", "fileForwarded", "fileBot", "fileDelivery", "fileWebhook", "fileAttachments"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			r, w := io.Pipe()
			defer func() { _ = r.Close() }()
			m, fake := startupFixture(t, dir, mode, w)
			switch mode {
			case "public":
				fake.s.ch.Type = "O"
			case "notbot":
				fake.s.me.IsBot = false
			}
			q := request{Operation: sum([]byte("operation")), Phase: "armed"}
			if mode == "consumed" || mode == "reboot" {
				q.Nonce = sum([]byte("old"))
				q.Phase = "check"
			}
			if mode == "reboot" {
				q.Phase = "released"
			}
			if mode != "missing" {
				saveStartup(t, dir, q)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { err := m.Init(ctx); _ = w.Close(); done <- err }()
			if mode == "missing" || mode == "consumed" || mode == "reboot" {
				err := <-done
				if (err == nil) != (mode == "reboot") || fake.mm != 2 || fake.core != 0 {
					t.Fatal("unexpected startup on stale/missing record")
				}
				return
			}
			// Drain the complete slog record. A JSON decoder can leave the
			// newline in the synchronous pipe, blocking Init after "ready".
			lines := bufio.NewReader(r)
			event := func(expected string) {
				t.Helper()
				line, err := lines.ReadBytes('\n')
				if err != nil {
					t.Fatal(err)
				}
				var e struct{ Time, Level, Msg, Operation, Boot, Result, Stage string }
				dec := json.NewDecoder(bytes.NewReader(line))
				dec.DisallowUnknownFields()
				if dec.Decode(&e) != nil || e.Msg != "counsel_transition_v1" || e.Operation != q.Operation || len(e.Boot) != 64 || e.Result != expected || q.Nonce != "" && q.Nonce != e.Boot {
					t.Fatal("unexpected result", e.Result)
				}
				if expected == "refused" {
					if e.Stage == "" || e.Stage != failures[mode] {
						t.Errorf("wrong refusal stage: got %q want %q", e.Stage, failures[mode])
					}
				} else if bytes.Contains(line, []byte(`"stage"`)) {
					t.Error("unexpected stage on success")
				}
				q.Nonce = e.Boot
			}
			event("ready")
			q.Phase = "check"
			q.Posts = fake.s.req.Posts
			switch mode {
			case "badboot":
				q.Nonce = sum([]byte("other"))
			case "scope":
				q.Posts[0].ID = strings.Repeat("x", 26)
			case "third":
				q.Posts = append(q.Posts, q.Posts[1])
			case "early":
				q.Phase = "released"
				q.Posts = nil
			}
			saveStartup(t, dir, q)
			switch mode {
			case "ok", "prior", "cancel", "stale", "files":
				event("matched")
				select {
				case <-done:
					t.Fatal("admitted before release")
				case <-time.After(190 * time.Millisecond):
				}
				if mode == "cancel" {
					cancel()
				} else {
					q.Phase = "released"
					q.Posts = nil
					if mode == "stale" {
						q.Operation = sum([]byte("other"))
					}
					saveStartup(t, dir, q)
				}
			case "early", "badboot":
			default:
				event("refused")
				cancel()
			}
			err := <-done
			if (err == nil) != (mode == "ok" || mode == "prior" || mode == "files") {
				t.Fatal("unexpected startup status")
			}
			if err == nil && (fake.core != 20 || fake.inputReads != 2) {
				t.Fatal("missing or duplicate history or input receipt reads")
			}
			if (mode == "scope" || mode == "third" || mode == "badboot" || mode == "history" || mode == "early") && (fake.mm != 2 || fake.core != 0) {
				t.Fatal("source read without permission")
			}
			for _, c := range m.connections {
				if c.runtime.ready.Load() || c.runtime.initialized || c.runtime.running != 0 {
					t.Fatal("runtime started inside guard")
				}
			}
			if mode == "files" {
				if fake.mm != 26+fake.inputReads || fake.sessions != 0 {
					t.Fatal("unexpected read for native files")
				}
				verifyReleasedReplay(t, ctx, m, fake)
			}
		})
	}
}
