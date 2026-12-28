package orpheus

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/sandbox"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

func TestRunPreservesNativeHookFailure(t *testing.T) {
	var source api.Run
	if err := json.Unmarshal([]byte(`{"status":"failed","error":{"code":"hook_failed"},"hooks":[{"name":"before_run","error":{"code":"hook_failed"},"exit_code":1,"signal":null},{"name":"after_run","signal":15}]}`), &source); err != nil {
		t.Fatal(err)
	}
	v := run(source)
	if v.Error != "hook_failed" || len(v.Hooks) != 2 || v.Hooks[0].Error != "hook_failed" || v.Hooks[0].ExitCode == nil || *v.Hooks[0].ExitCode != 1 || v.Hooks[0].Signal != nil || v.Hooks[1].ExitCode != nil || v.Hooks[1].Signal == nil || *v.Hooks[1].Signal != 15 {
		t.Fatal("hook error, exit status or signal lost in the Core response")
	}
}

func TestSessionReadsImmutableServiceCodes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.SessionPage{Items: []api.Session{{
			ID: uuid.New(), Namespace: new("mattermost/assistant"),
			Configuration: api.Configuration{Sandbox: api.SandboxConfiguration{Template: "original", Services: []api.Service{
				{Code: "kord", Name: "Kord source"},
				{Code: "marketing-google", Name: "Unrelated service"},
			}}},
		}}})
	}))
	defer server.Close()
	client, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: server.URL}}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.Sessions(t.Context(), "mattermost/assistant", "")
	if err != nil || len(got) != 1 || got[0].SandboxTemplate != "original" || !slices.Equal(got[0].Services, []string{"kord", "marketing-google"}) {
		t.Fatal("accepted service metadata lost", err)
	}
}

func TestSessionRecoversOnlyExactPinnedLocalExport(t *testing.T) {
	for _, hook := range []string{"", sandbox.BeforeRun(), sandbox.AfterRun(), sandbox.LocalBeforeRun(""), sandbox.LocalAfterRun(), sandbox.LocalAfterRun() + "# changed\n"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{
				"id": uuid.NewString(), "namespace": "mattermost/assistant",
				"configuration": map[string]any{"hooks": map[string]any{"after_run": hook}},
			}}})
		}))
		client, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: server.URL}}, "synthetic")
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		sessions, err := client.Sessions(t.Context(), "mattermost/assistant", "")
		server.Close()
		if err != nil || len(sessions) != 1 {
			t.Fatal("session load failed", err)
		}
		if sessions[0].LocalFiles != (hook == sandbox.LocalAfterRun()) {
			t.Fatal("immutable export configuration was lost or misclassified")
		}
	}
}

func TestPaginationBeyond200Items(t *testing.T) {
	for _, kind := range []string{"sessions", "runs", "history"} {
		t.Run(kind, func(t *testing.T) {
			sid, rid := uuid.NewString(), uuid.NewString()
			pages := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				pages++
				offset := 0
				if cursor := r.URL.Query().Get("cursor"); cursor != "" {
					var err error
					offset, err = strconv.Atoi(cursor)
					if err != nil {
						t.Error(err)
					}
				}
				if r.URL.Query().Get("limit") != "200" || offset != (pages-1)*200 {
					t.Error("unexpected pagination", r.URL.RawQuery)
				}
				items := []any{}
				for i := offset; i < min(offset+200, 405); i++ {
					id := uuid.NewSHA1(uuid.Nil, []byte(strconv.Itoa(i))).String()
					var item any
					switch kind {
					case "sessions":
						item = map[string]any{"id": id, "allow_multiple_runs": i%2 == 0, "namespace": "mattermost/assistant", "created_at": time.Unix(1, 0), "configuration": map[string]any{"limits": map[string]int{"max_session_tokens": 100}}}
					case "runs":
						item = map[string]any{"id": id, "session_id": sid, "number": i + 1, "status": "completed"}
					case "history":
						item = map[string]any{"type": "message", "message": map[string]any{"id": id, "run_id": rid, "role": "assistant", "kind": "answer", "text": strconv.Itoa(i), "position": map[string]int{"item_index": i}}}
					}
					items = append(items, item)
				}
				var next *string
				if offset+200 < 405 {
					next = new(strconv.Itoa(offset + 200))
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_cursor": next, "event_cursor": "500"})
			}))
			defer server.Close()
			client, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: server.URL}}, "token")
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			switch kind {
			case "sessions":
				items, e := client.Sessions(t.Context(), "mattermost/assistant", "")
				err = e
				for i, item := range items {
					if item.AllowMultipleRuns != (i%2 == 0) {
						t.Fatal("session run policy was not preserved", i, item.AllowMultipleRuns)
					}
					ids = append(ids, item.ID)
				}
			case "runs":
				items, e := client.Runs(t.Context(), sid)
				err = e
				for _, item := range items {
					ids = append(ids, item.ID)
				}
			case "history":
				items, e := client.History(t.Context(), sid)
				err = e
				for _, item := range items {
					ids = append(ids, item.ID)
				}
			}
			if err != nil || len(ids) != 405 || pages != 3 {
				t.Fatalf("items=%d pages=%d err=%v", len(ids), pages, err)
			}
			for i, id := range ids {
				if id != uuid.NewSHA1(uuid.Nil, []byte(strconv.Itoa(i))).String() {
					t.Fatal("item skipped, reordered or duplicated", i)
				}
			}
		})
	}
}

func TestSubmitUsesTypedClientAndStableKey(t *testing.T) {
	var bodies [][]byte
	var keys []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private" {
			t.Error("missing bearer")
		}
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		b, e := io.ReadAll(r.Body)
		if e != nil {
			t.Error(e)
		}
		bodies = append(bodies, b)
		w.WriteHeader(202)
		_ = json.NewEncoder(w).Encode(map[string]string{"session_id": uuid.NewString(), "run_id": uuid.NewString(), "message_id": uuid.NewString()})
	}))
	defer s.Close()
	t.Setenv("ORPHEUS_BASE_URL", "http://orpheus:8080")
	t.Setenv("WORKFLOWS_DIR", "../../workflows")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Orpheus.BaseURL = s.URL
	c, err := New(cfg, "private")
	if err != nil {
		t.Fatal(err)
	}
	env := conversation.Envelope{Schema: 1, Source: "chat", Workflow: "assistant", Channel: "aaaaaaaaaaaaaaaaaaaaaaaaaa", Root: "bbbbbbbbbbbbbbbbbbbbbbbbbb", Anchor: "cccccccccccccccccccccccccc", Kind: "initial", Render: conversation.Render{Version: 1, MaxChars: 64}, TriggerIDs: []string{"cccccccccccccccccccccccccc"}, Request: attachments.Request{Schema: 1, SourceID: "chat"}}
	text := "hello"
	for range 2 {
		if _, err = c.Submit(t.Context(), cfg.Workflows[0], env, []conversation.InputMessage{{Text: text}}, "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if keys[0] != keys[1] || string(bodies[0]) != string(bodies[1]) {
		t.Fatal("retry changed request")
	}
	if strings.Contains(string(bodies[0]), "private") {
		t.Fatal("bearer included in request body")
	}
	var body map[string]json.RawMessage
	_ = json.Unmarshal(bodies[0], &body)
	if len(body["env_from"]) == 0 || len(body["input_fingerprint"]) == 0 {
		t.Fatal("run environment or fingerprint missing")
	}
	var submitted struct {
		Text     string                `json:"text"`
		Metadata conversation.Envelope `json:"metadata"`
	}
	var request struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(bodies[0], &request); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(request.Messages[0], &submitted); err != nil {
		t.Fatal(err)
	}
	if submitted.Text != "hello" || submitted.Metadata.Anchor != env.Anchor || strings.Contains(submitted.Text, "orpheus_mattermost_input") {
		t.Fatalf("metadata leaked into model text: %+v", submitted)
	}
	changed := env
	changed.Render.Commentary = !env.Render.Commentary
	if _, err := c.Submit(t.Context(), cfg.Workflows[0], changed, []conversation.InputMessage{{Text: text}}, "", "", ""); err != nil {
		t.Fatal(err)
	}
	var changedBody map[string]json.RawMessage
	if err := json.Unmarshal(bodies[2], &changedBody); err != nil {
		t.Fatal(err)
	}
	if string(changedBody["input_fingerprint"]) == string(body["input_fingerprint"]) {
		t.Fatal("metadata change did not change input fingerprint")
	}
	var session struct {
		Configuration struct {
			Agent struct {
				Instructions string `json:"instructions"`
			} `json:"agent"`
		} `json:"configuration"`
	}
	if err := json.Unmarshal(bodies[0], &session); err != nil {
		t.Fatal(err)
	}
	if session.Configuration.Agent.Instructions != cfg.Workflows[0].Instructions {
		t.Fatal("connector changed workflow instructions")
	}
}
func TestLocalPolicySubmitKeepsTransportCredentialsLocal(t *testing.T) {
	for _, services := range [][]string{nil, {"kord-google"}} {
		t.Run(fmt.Sprint(services), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Env               map[string]string
					EnvFrom           []string        `json:"env_from"`
					AccessContext     json.RawMessage `json:"access_context"`
					AllowMultipleRuns bool            `json:"allow_multiple_runs"`
					Configuration     struct {
						Hooks   json.RawMessage
						Sandbox struct {
							EnvFrom  []string `json:"env_from"`
							Services []string
						}
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if len(body.Env)+len(body.EnvFrom)+len(body.Configuration.Sandbox.EnvFrom) != 0 || body.AllowMultipleRuns || len(body.AccessContext) != 0 {
					t.Error("unexpected transport credentials, hooks, provider context or reuse")
				}
				if (len(services) == 0) != (len(body.Configuration.Hooks) == 0) {
					t.Error("local hook selection mismatch")
				}
				if !slices.Equal(body.Configuration.Sandbox.Services, services) {
					t.Error("selected services changed")
				}
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(map[string]string{"session_id": uuid.NewString(), "run_id": uuid.NewString(), "message_id": uuid.NewString()})
			}))
			defer s.Close()
			cfg := config.Config{MaxRequestBytes: 1 << 20}
			cfg.Orpheus.BaseURL = s.URL
			c, err := New(cfg, "synthetic")
			if err != nil {
				t.Fatal(err)
			}
			w := config.Workflow{Access: &config.Access{ChannelOnly: len(services) == 0, LocalServices: len(services) > 0}, Services: services}
			w.Mattermost.TokenEnv = "PRIVATE_BOT_TOKEN"
			env := conversation.Envelope{Anchor: "example", AccessContext: &api.AccessContext{}}
			if _, err = c.Submit(t.Context(), w, env, []conversation.InputMessage{{Text: "test"}}, "", "", ""); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestPreviousFileScriptsPreserveCredentialFreeHooks(t *testing.T) {
	t.Setenv("ORPHEUS_BASE_URL", "http://orpheus:8080")
	t.Setenv("WORKFLOWS_DIR", "../../workflows")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	w := cfg.Workflows[0]
	const previous = "1:95d81b68bf2e376d9c373c72c6eec622f9cc14d6515281aafe01b60ce9fc554a"
	// Exercise each per-chat input mode after the workflow revision check.
	for _, mode := range []config.Access{{LocalServices: true}, {LocalServices: true, LocalFiles: true}, {ConnectorInput: true}, {ConnectorInput: true, LocalFiles: true}} {
		w.Access = &mode
		h := conversation.FileHooks{TimeoutSeconds: w.HookTimeoutSeconds,
			Before:          attachments.Hash([]byte("local command with installers\n")),
			ConnectorBefore: attachments.Hash([]byte(sandbox.LocalBeforeRun("")))}
		if mode.LocalFiles {
			h.After = attachments.Hash([]byte(sandbox.LocalAfterRun()))
		}
		s := conversation.Session{Revision: previous, LastRunRevision: previous, Hooks: h, Services: []string{"kord"}, FileScriptRefresh: true}
		if update, err := FileScriptUpdate(w, s); err != nil || update != nil {
			t.Fatal("local session requested a transport script", err)
		}
		s.Hooks.ConnectorBefore = sandbox.PreviousBeforeRunSHA256
		s.Hooks.After = sandbox.PreviousAfterRunSHA256
		if update, err := FileScriptUpdate(w, s); err == nil || update != nil {
			t.Fatal("local session accepted a transport script")
		}
	}
}

func TestSessionPagination(t *testing.T) {
	pages := 0
	requestKey := uuid.New()
	anchor := strings.Repeat("x", 26)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		if pages == 2 && r.URL.Query().Get("cursor") != "next" {
			t.Error("cursor not propagated")
		}
		var next *string
		if pages == 1 {
			next = new("next")
		}
		session := map[string]any{"id": uuid.NewString(), "namespace": "mattermost/assistant", "created_at": time.Now(), "configuration": map[string]any{"limits": map[string]int{"max_session_tokens": 100}}}
		if pages == 2 {
			session["file_script_attempts"] = []api.FileScriptAttempt{}
			session["model_refusals"] = []any{map[string]any{
				"request_key": requestKey, "anchor": anchor, "revision": "old", "input_hash": strings.Repeat("a", 64),
				"versions": []any{map[string]any{"id": anchor, "edit_at": 1234, "sha256": strings.Repeat("b", 64)}},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{session}, "next_cursor": next})
	}))
	defer server.Close()
	c, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: server.URL}, HTTPTimeout: config.Duration(time.Second)}, "token")
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := c.Sessions(t.Context(), "mattermost/assistant", "")
	if err != nil || len(sessions) != 2 || pages != 2 {
		t.Fatal(len(sessions), pages, err)
	}
	if sessions[0].FileScriptAttempts != nil || sessions[1].FileScriptAttempts == nil || len(*sessions[1].FileScriptAttempts) != 0 {
		t.Fatal("empty journal indistinguishable from an old Core")
	}
	want := []api.ModelRefusal{{
		RequestKey: requestKey, Anchor: anchor, Revision: "old", InputHash: strings.Repeat("a", 64),
		Versions: []api.RefusedVersion{{ID: anchor, EditAt: 1234, Sha256: strings.Repeat("b", 64)}},
	}}
	if sessions[0].ModelRefusals != nil || !reflect.DeepEqual(sessions[1].ModelRefusals, &want) {
		t.Fatal("model refusal lost or attached to the wrong session")
	}
}

func TestSnapshotReadsMessageMetadata(t *testing.T) {
	key := conversation.Key{Source: "chat", Workflow: "assistant", Channel: strings.Repeat("a", 26), Root: strings.Repeat("b", 26)}
	envelope := conversation.Envelope{Schema: 1, Source: key.Source, Workflow: key.Workflow, Channel: key.Channel, Root: key.Root, Anchor: strings.Repeat("c", 26), Kind: "initial", TriggerIDs: []string{strings.Repeat("c", 26)}, Render: conversation.Render{Version: 2, MaxChars: 12000}}
	envelope.Revision = "original"
	hooks := api.HooksConfiguration{BeforeRun: new("old script plus installers\n"), AfterRun: new("old exporter\n"), TimeoutSeconds: 100}
	sid, rid := uuid.NewString(), uuid.NewString()
	attempt := api.FileScriptAttempt{RequestKey: uuid.New(), Anchor: envelope.Anchor, TriggerPostIds: envelope.TriggerIDs, Status: "confirmed"}
	refused := api.FileScriptAttempt{RequestKey: uuid.New(), Anchor: strings.Repeat("d", 26), TriggerPostIds: []string{strings.Repeat("d", 26)}, Status: "failed", Reason: new(api.FileScriptAttemptReasonServiceScopeChanged)}
	includeMetadata := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/sessions":
			_ = json.NewEncoder(w).Encode(api.SessionPage{Items: []api.Session{{
				ID: uuid.MustParse(sid), Namespace: new(key.Namespace()), ExternalKey: new(key.External()), CreatedAt: time.Now(),
				FileScriptRefresh: true, FileScriptBeforeRunSha256: new(sandbox.PreviousBeforeRunSHA256),
				FileScriptAttempts: &[]api.FileScriptAttempt{attempt, refused},
				Configuration:      api.Configuration{Hooks: hooks, Sandbox: api.SandboxConfiguration{Services: []api.Service{{Code: "kord"}}}},
			}}})
		case strings.HasSuffix(r.URL.Path, "/runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"id": rid, "session_id": sid, "number": 1, "status": "completed"}}})
		case strings.HasSuffix(r.URL.Path, "/history"):
			message := map[string]any{"id": uuid.NewString(), "run_id": rid, "role": "user", "text": "clean task", "external_key": key.MessageKey(envelope.Anchor)}
			if includeMetadata {
				message["metadata"] = envelope
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"type": "message", "message": message}}, "event_cursor": "1"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	c, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: server.URL}}, "token")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := c.Snapshot(t.Context(), key)
	if err != nil || len(snapshot.Sessions) != 1 || len(snapshot.Sessions[0].Messages) != 1 {
		t.Fatalf("metadata snapshot missing: %+v %v", snapshot, err)
	}
	session := snapshot.Sessions[0]
	if session.FileScriptAttempts == nil || len(*session.FileScriptAttempts) != 2 ||
		(*session.FileScriptAttempts)[0].RequestKey != attempt.RequestKey ||
		(*session.FileScriptAttempts)[0].Reason != nil ||
		!reflect.DeepEqual((*session.FileScriptAttempts)[1], refused) ||
		!slices.Equal((*session.FileScriptAttempts)[0].TriggerPostIds, envelope.TriggerIDs) {
		t.Fatal("snapshot lost the script reservation")
	}
	if !session.FileScriptRefresh || session.Hooks.ConnectorBefore != sandbox.PreviousBeforeRunSHA256 ||
		session.Revision != envelope.Revision || session.LastRunRevision != envelope.Revision ||
		session.Hooks.Before != attachments.Hash([]byte(*hooks.BeforeRun)) || session.Hooks.After != attachments.Hash([]byte(*hooks.AfterRun)) || session.Hooks.TimeoutSeconds != 100 {
		t.Fatal("lost Core's exact script snapshot")
	}
	message := session.Messages[0]
	decoded, err := conversation.Decode(message.Metadata)
	if err != nil || decoded.Anchor != envelope.Anchor || message.Text != "clean task" {
		t.Fatalf("bad input snapshot: %+v %v", message, err)
	}
	includeMetadata = false
	if _, err := c.Snapshot(t.Context(), key); err == nil {
		t.Fatal("owned input without metadata accepted")
	}
}

func TestSnapshotPreservesHistoryOrder(t *testing.T) {
	key := conversation.Key{Source: "chat", Workflow: "assistant", Channel: strings.Repeat("a", 26), Root: strings.Repeat("b", 26)}
	envelope := conversation.Envelope{Schema: 1, Source: key.Source, Workflow: key.Workflow, Channel: key.Channel, Root: key.Root, Anchor: strings.Repeat("c", 26), Kind: "initial", TriggerIDs: []string{strings.Repeat("c", 26)}, Render: conversation.Render{Version: 2, MaxChars: 12000}}
	sid, rid := uuid.NewString(), uuid.NewString()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"id": sid, "namespace": key.Namespace(), "external_key": key.External(), "created_at": time.Now(), "configuration": map[string]any{"limits": map[string]int{"max_session_tokens": 1000}}}}})
		case strings.HasSuffix(r.URL.Path, "/runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"id": rid, "session_id": sid, "number": 1, "status": "completed"}}})
		case strings.HasSuffix(r.URL.Path, "/history"):
			// The core history endpoint orders injected and turn input messages.
			last := map[string]any{"id": uuid.NewString(), "run_id": rid, "role": "user", "text": "second", "external_key": key.MessageKey(envelope.Anchor), "metadata": envelope, "registered_sequence": "2", "position": map[string]int{"run_number": 1, "item_index": 1}}
			first := map[string]any{"id": uuid.NewString(), "run_id": rid, "role": "user", "text": "first", "registered_sequence": "1"}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"type": "message", "message": first}, map[string]any{"type": "message", "message": last}}, "event_cursor": "2"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	c, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: server.URL}}, "token")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := c.Snapshot(t.Context(), key)
	if err != nil || len(snapshot.Sessions) != 1 || len(snapshot.Sessions[0].Messages) != 2 || snapshot.Sessions[0].Messages[0].Text != "first" || snapshot.Sessions[0].Messages[1].Text != "second" {
		t.Fatalf("batch order lost: %+v %v", snapshot, err)
	}
}
func TestErrorsDoNotEchoServerSecrets(t *testing.T) {
	res := &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"bad", "message":"TOP_SECRET"}}`))}
	_, err := decode[map[string]any](res, nil)
	if err == nil || strings.Contains(err.Error(), "TOP_SECRET") || Code(err) != "bad" {
		t.Fatal(err)
	}
}

func TestSSEReconnectRetainsCursor(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		want := "0"
		if calls > 1 {
			want = "42"
		}
		if r.URL.Query().Get("after") != want {
			t.Error("SSE cursor not retained")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if calls == 1 {
			_, _ = w.Write([]byte("id: 42\ndata: {}\n\n"))
		}
	}))
	defer s.Close()
	c, e := New(config.Config{Orpheus: config.Endpoint{BaseURL: s.URL}}, "token")
	if e != nil {
		t.Fatal(e)
	}
	sid := uuid.NewString()
	notifications := 0
	for range 2 {
		if e = c.Watch(t.Context(), sid, func() { notifications++ }); e != nil {
			t.Fatal(e)
		}
	}
	if notifications != 1 {
		t.Fatal(notifications)
	}
}

func TestHistoryWatermarkSeedsFirstSSESubscription(t *testing.T) {
	history := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/history") {
			history++
			var next *string
			cursor := "17"
			if history == 1 {
				next = new("page2")
			} else {
				cursor = "21"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "event_cursor": cursor, "next_cursor": next})
			return
		}
		if r.URL.Query().Get("after") != "17" {
			t.Error("SSE did not start from history snapshot watermark", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "text/event-stream")
	}))
	defer server.Close()
	c, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: server.URL}}, "token")
	if err != nil {
		t.Fatal(err)
	}
	sid := uuid.NewString()
	if _, err = c.History(t.Context(), sid); err != nil {
		t.Fatal(err)
	}
	if err = c.Watch(t.Context(), sid, func() {}); err != nil {
		t.Fatal(err)
	}
}

func TestSubmitSeparatesSessionAndRunEnvironment(t *testing.T) {
	for _, selection := range []struct{ refs, services []string }{
		{},
		{refs: []string{"WORKER_TOKEN_A", "WORKER_TOKEN_B"}},
		{services: []string{"gitlab", "redmine"}},
		{refs: []string{"WORKER_TOKEN_A"}, services: []string{"gitlab"}},
	} {
		refs, services := selection.refs, selection.services
		var selected *string
		if len(refs) != 0 {
			selected = new("test--new")
		}
		for _, operation := range []string{"session", "run", "message"} {
			t.Run(operation+strconv.Itoa(len(refs))+strconv.Itoa(len(services)), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body struct {
						AllowMultipleRuns *bool   `json:"allow_multiple_runs"`
						ModelProfile      *string `json:"model_profile"`
						Messages          []struct {
							Text     string         `json:"text"`
							Metadata map[string]any `json:"metadata"`
						} `json:"messages"`
						Configuration *struct {
							Sandbox struct {
								EnvFrom  []string `json:"env_from"`
								Services []string `json:"services"`
							} `json:"sandbox"`
						} `json:"configuration"`
						EnvFrom  []string `json:"env_from"`
						Services []string `json:"services"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if len(body.Messages) != 2 || body.Messages[0].Text != "first" || body.Messages[0].Metadata != nil || body.Messages[1].Text != "hello" || body.Messages[1].Metadata == nil {
						t.Error("batch order, text or metadata changed")
					}
					if operation == "run" && selected != nil {
						if body.ModelProfile == nil || *body.ModelProfile != *selected {
							t.Error("selected model missing on next run")
						}
					} else if body.ModelProfile != nil {
						t.Error("unexpected model override")
					}
					if _, ok := body.Messages[1].Metadata["model_profile"]; ok {
						t.Error("model override in message metadata")
					}
					if operation == "session" {
						if body.AllowMultipleRuns == nil || !*body.AllowMultipleRuns {
							t.Error("Mattermost sessions must allow subsequent runs")
						}
						if body.Configuration == nil || !slices.Equal(body.Configuration.Sandbox.EnvFrom, refs) || !slices.Equal(body.Configuration.Sandbox.Services, services) {
							t.Error("session environment or service references missing")
						}
					} else if body.Configuration != nil {
						t.Error("session configuration sent with run or message")
					}
					if operation != "session" && body.AllowMultipleRuns != nil {
						t.Error("session run policy sent with run or message")
					}
					if len(body.Services) != 0 {
						t.Error("session services sent at run or message scope")
					}
					if operation == "message" {
						if len(body.EnvFrom) != 0 {
							t.Error("message contains environment references")
						}
					} else if !slices.Equal(body.EnvFrom, []string{"MATTERMOST_BOT_TOKEN"}) {
						t.Error("run must receive only Mattermost token reference")
					}
					w.WriteHeader(http.StatusAccepted)
					_ = json.NewEncoder(w).Encode(map[string]string{"session_id": uuid.NewString(), "run_id": uuid.NewString(), "message_id": uuid.NewString()})
				}))
				defer server.Close()
				client, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: server.URL}, MaxRequestBytes: 1 << 20}, "token")
				if err != nil {
					t.Fatal(err)
				}
				workflow := config.Workflow{EnvFrom: refs, Services: services, Mattermost: config.Endpoint{TokenEnv: "MATTERMOST_BOT_TOKEN"}}
				var sessionID, runID string
				if operation != "session" {
					sessionID = uuid.NewString()
				}
				if operation == "message" {
					runID = uuid.NewString()
				}
				if _, err := client.Submit(t.Context(), workflow, conversation.Envelope{ModelProfile: selected}, []conversation.InputMessage{{Text: "first"}, {Text: "hello"}}, sessionID, runID, ""); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestLocalProviderSubmitPreservesVerifiedContextAndLocalHooks(t *testing.T) {
	for _, scenario := range []string{"verified", "missing context", "continued thread"} {
		t.Run(scenario, func(t *testing.T) {
			calls := 0
			expected := &api.AccessContext{ScopeContext: api.AccessScopeContext{"policy_space_id": json.RawMessage(`"test.peer"`), "reader_user_ids": json.RawMessage(`[42]`)}}
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
				calls++
				var body struct {
					AccessContext     *api.AccessContext `json:"access_context"`
					Env               map[string]string
					EnvFrom           []string `json:"env_from"`
					AllowMultipleRuns bool     `json:"allow_multiple_runs"`
					Configuration     struct {
						Hooks struct {
							BeforeRun string `json:"before_run"`
							AfterRun  string `json:"after_run"`
						}
						Sandbox struct {
							EnvFrom  []string `json:"env_from"`
							Services []string
						}
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				got, _ := json.Marshal(body.AccessContext)
				want, _ := json.Marshal(expected)
				if string(got) != string(want) {
					t.Error("verified context changed")
				}
				if len(body.Env)+len(body.EnvFrom)+len(body.Configuration.Sandbox.EnvFrom) != 0 {
					t.Error("transport secret reached the sandbox")
				}
				if body.AllowMultipleRuns != (scenario == "continued thread") {
					t.Error("session run policy does not follow the continuation flag")
				}
				if body.Configuration.Hooks.BeforeRun != sandbox.LocalBeforeRun("print('trusted')") || body.Configuration.Hooks.AfterRun != sandbox.LocalAfterRun() {
					t.Error("local prepare/export replaced")
				}
				if !slices.Equal(body.Configuration.Sandbox.Services, []string{"local-memory", "kord_protected"}) {
					t.Error("selected services changed")
				}
				out.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(out).Encode(map[string]string{"session_id": uuid.NewString(), "run_id": uuid.NewString(), "message_id": uuid.NewString()})
			}))
			defer server.Close()
			c, err := New(config.Config{MaxRequestBytes: 1 << 20, Orpheus: config.Endpoint{BaseURL: server.URL}}, "synthetic")
			if err != nil {
				t.Fatal(err)
			}
			w := config.Workflow{Access: &config.Access{LocalServices: true, LocalProviderContext: true, LocalFiles: true, ContinueThreadSessions: scenario == "continued thread"}, Services: []string{"local-memory", "kord_protected"}, LocalBeforeRunPython: "print('trusted')"}
			w.Mattermost.TokenEnv = "PRIVATE_BOT_TOKEN"
			env := conversation.Envelope{Anchor: "example", AccessContext: expected}
			if scenario == "missing context" {
				env.AccessContext = nil
			}
			_, err = c.Submit(t.Context(), w, env, []conversation.InputMessage{{Text: "synthetic"}}, "", "", "")
			if scenario == "missing context" {
				if err == nil || calls != 0 {
					t.Fatal("missing context reached core")
				}
				return
			}
			if err != nil || calls != 1 {
				t.Fatal("submit failed", err, calls)
			}
		})
	}
}

func TestOrdinarySubmitOnlyCreatesFreshSessionWithExplicitEmptyServices(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body api.CreateSession
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("bad request")
		}
		c := body.Configuration
		if c.Agent.Profile != "counsel-ordinary" || calls == 1 && (c.Agent.Instructions == nil || *c.Agent.Instructions != "verified role instructions") || calls == 2 && c.Agent.Instructions != nil ||
			c.Sandbox.Template != "clean-template" || c.Sandbox.Env == nil || len(*c.Sandbox.Env) != 0 || c.Sandbox.EnvFrom == nil || len(*c.Sandbox.EnvFrom) != 0 ||
			c.Sandbox.Services == nil || len(*c.Sandbox.Services) != 0 || c.Hooks != nil || body.AccessContext != nil || body.AllowMultipleRuns == nil || *body.AllowMultipleRuns ||
			body.Env == nil || len(*body.Env) != 0 || body.EnvFrom == nil || len(*body.EnvFrom) != 0 {
			t.Error("ordinary session inherited resources or lost its role")
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]string{"session_id": uuid.NewString(), "run_id": uuid.NewString(), "message_id": uuid.NewString()})
	}))
	defer s.Close()
	c, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: s.URL}, MaxRequestBytes: 1 << 20}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	w := config.Workflow{Profile: "counsel-ordinary", SandboxTemplate: "clean-template", Instructions: "verified role instructions", Access: &config.Access{ChannelOnly: true, OrdinaryAgentUse: true}}
	input := []conversation.InputMessage{{Text: "synthetic question"}}
	e := conversation.Envelope{Anchor: "synthetic", AccessContext: &api.AccessContext{}}
	if _, err = c.Submit(t.Context(), w, e, input, "", "", ""); err != nil {
		t.Fatal(err)
	}
	w.Instructions = ""
	if _, err = c.Submit(t.Context(), w, e, input, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Submit(t.Context(), w, e, input, uuid.NewString(), "", ""); err == nil {
		t.Fatal("old workspace reused")
	}
	e.Request.Files = []attachments.InputFile{{FileID: "fake"}}
	if _, err = c.Submit(t.Context(), w, e, input, "", "", ""); err == nil || calls != 2 {
		t.Fatal("file or reused workspace was submitted")
	}
}

func TestSignedConnectorInputUsesOnlyRunServices(t *testing.T) {
	bodySeen := 0
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		bodySeen++
		var body api.CreateSession
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.EnvFrom == nil || len(*body.EnvFrom) != 0 || body.Env == nil || len(*body.Env) != 0 ||
			body.Configuration.Sandbox.EnvFrom != nil || body.AccessContext == nil || body.AccessContext.Assignment == nil ||
			body.Configuration.Sandbox.Services == nil || !slices.Equal(*body.Configuration.Sandbox.Services, []string{"kord", "google-tools"}) ||
			body.Configuration.Hooks == nil || *body.Configuration.Hooks.BeforeRun != sandbox.LocalBeforeRun("") || body.Configuration.Hooks.AfterRun != nil {
			t.Error("expected only credential-free prepare and selected services with the signed context")
		}
		out.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(out).Encode(map[string]string{"session_id": uuid.NewString(), "run_id": uuid.NewString(), "message_id": uuid.NewString()})
	}))
	defer server.Close()
	client, err := New(config.Config{MaxRequestBytes: 1 << 20, Orpheus: config.Endpoint{BaseURL: server.URL}}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	w := config.Workflow{AgentID: "example", Access: &config.Access{ConnectorInput: true}, Services: []string{"kord", "google-tools"}, Mattermost: config.Endpoint{TokenEnv: "PRIVATE_BOT_TOKEN"}}
	e := conversation.Envelope{ConnectorInput: true, AccessContext: &api.AccessContext{Assignment: new(json.RawMessage(`{"fixture":true}`))}}
	input := []conversation.InputMessage{{Text: "test"}}
	if _, err = client.Submit(t.Context(), w, e, input, "", "", ""); err != nil {
		t.Fatal(err)
	}
	e.AccessContext.Assignment = nil
	if _, err = client.Submit(t.Context(), w, e, input, "", "", ""); err == nil {
		t.Error("accepted unsigned request")
	}
	if bodySeen != 1 {
		t.Errorf("submitted %d requests", bodySeen)
	}
}

func TestSignedConnectorInputWithLocalFilesInstallsLocalExport(t *testing.T) {
	var hooks *api.HooksInput
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		var body api.CreateSession
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		hooks = body.Configuration.Hooks
		out.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(out).Encode(map[string]string{"session_id": uuid.NewString(), "run_id": uuid.NewString(), "message_id": uuid.NewString()})
	}))
	defer server.Close()
	client, err := New(config.Config{MaxRequestBytes: 1 << 20, Orpheus: config.Endpoint{BaseURL: server.URL}}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	w := config.Workflow{AgentID: "example", Access: &config.Access{ConnectorInput: true, LocalFiles: true, LocalFilesOriginal: true}, Services: []string{"kord", "local-output"}, Mattermost: config.Endpoint{TokenEnv: "PRIVATE_BOT_TOKEN"}}
	e := conversation.Envelope{ConnectorInput: true, LocalFiles: true, LocalFilesOriginal: true, AccessContext: &api.AccessContext{Assignment: new(json.RawMessage(`{"fixture":true}`))}}
	if _, err = client.Submit(t.Context(), w, e, []conversation.InputMessage{{Text: "test"}}, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if hooks == nil || hooks.BeforeRun == nil || *hooks.BeforeRun != sandbox.LocalBeforeRun("") || hooks.AfterRun == nil || *hooks.AfterRun != sandbox.LocalAfterRun() {
		t.Error("connector input with local files must install the pinned prepare and export hooks")
	}
}

func TestContinuousAssignmentSignsBothAdmissions(t *testing.T) {
	for name, digest := range map[string]string{"files": "", "skills": strings.Repeat("a", 64)} {
		t.Run(name, func(t *testing.T) { checkSignedAdmissions(t, digest) })
	}
}

func checkSignedAdmissions(t *testing.T, digest string) {
	t.Helper()
	before, after := fileCommands(digest)
	first, second := strings.Repeat("a", 26), strings.Repeat("b", 26)
	thread := conversation.Key{Source: "source", Workflow: "finance", Channel: "room", Root: "root"}
	secret := strings.Repeat("x", 40)
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", secret)
	sid := uuid.NewString()
	calls := []string{}
	var claim api.FileScriptClaim
	var claimed uuid.UUID
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		key, parseErr := uuid.Parse(r.Header.Get("Idempotency-Key"))
		if err != nil || parseErr != nil || !agentcontract.VerifyAssignmentRequest(secret, r.URL.Path, key, sha256.Sum256(body), r.Header.Get(agentcontract.AssignmentRequestHeader)) {
			t.Error("unsigned admission", err, parseErr)
		}
		if r.URL.Path == agentcontract.FileScriptAttemptPath(uuid.MustParse(sid)) {
			if json.Unmarshal(body, &claim) != nil || claim.Anchor != first ||
				!slices.Equal(claim.TriggerPostIds, []string{first, second}) {
				t.Error("wrong script reservation")
			}
			claimed = key
			calls = append(calls, r.URL.Path)
			_ = json.NewEncoder(out).Encode(api.FileScriptDecision{Submit: true})
			return
		}
		var run api.CreateRun
		if err := json.Unmarshal(body, &run); err != nil || len(run.Messages) != 1 || run.Messages[0].Metadata == nil ||
			strings.Contains(string(*run.Messages[0].Metadata), "expected_before_run_sha256") {
			t.Error("invalid input or file scripts in durable metadata")
		}
		if len(calls) >= 2 {
			if key != claimed || claim.RequestSha256 != attachments.Hash(body) {
				t.Error("run sent without a matching reservation")
			}
			if run.FileScripts == nil || run.FileScripts.BeforeRun != before || run.FileScripts.AfterRun != after ||
				run.FileScripts.ExpectedBeforeRunSha256 != attachments.Hash([]byte("previous command with installers\n")) ||
				run.FileScripts.ExpectedAfterRunSha256 != sandbox.PreviousAfterRunSHA256 {
				t.Error("signed update changed its preconditions or commands")
			}
		} else if run.FileScripts != nil {
			t.Error("credential-free session received a script replacement")
		}
		calls = append(calls, r.URL.Path)
		out.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(out).Encode(map[string]string{"session_id": sid, "run_id": uuid.NewString(), "message_id": uuid.NewString()})
	}))
	defer server.Close()
	client, err := New(config.Config{MaxRequestBytes: 1 << 20, Orpheus: config.Endpoint{BaseURL: server.URL}}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	w := config.Workflow{AgentID: "finance", ParticipantRouting: true, Access: &config.Access{ConnectorInput: true}, Services: []string{"kord"}, Mattermost: config.Endpoint{TokenEnv: "PRIVATE_BOT_TOKEN"}}
	actor := agentcontract.Principal{Namespace: "mm", ID: "owner", PrincipalID: "42"}
	a := agentcontract.Assignment{Schema: agentcontract.Version, ContinuousRun: true, InvocationID: thread.Invocation(first), Agent: "finance", Author: actor, Readers: []agentcontract.Principal{actor}, Delivery: agentcontract.Route{Connector: "mattermost", Source: thread.Source, Chat: thread.Channel, Thread: thread.Root, Message: first}, Audience: agentcontract.Audience{Kind: "exact", Instance: thread.Source, ChannelID: thread.Channel, ChannelType: "P", Complete: true}, Confirmation: agentcontract.Confirmation{ObservedAt: time.Now().UTC()}, Text: "sample"}
	if err = a.Seal(secret); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	e := conversation.Envelope{Source: thread.Source, Workflow: thread.Workflow, Channel: thread.Channel, Root: thread.Root,
		ConnectorInput: true, AccessContext: &api.AccessContext{Assignment: new(json.RawMessage(raw)), InvocationID: a.InvocationID}}
	var previous string
	for _, session := range []string{"", sid} {
		got, err := client.Submit(t.Context(), w, e, []conversation.InputMessage{{Text: "sample"}}, session, "", "")
		if err != nil {
			t.Fatal(err)
		}
		previous = got.RunID
	}
	w.Access.ConnectorInput, e.ConnectorInput = false, false
	w.SkillBundleSHA256 = digest
	w.EffectiveRevision = "1:" + strings.Repeat("c", 64)
	if digest != "" {
		w.EffectiveRevision += ":skills:" + digest
	}
	e.Revision, e.Anchor, e.TriggerIDs = w.EffectiveRevision, first, []string{first, second}
	e.Versions = []conversation.Version{
		conversation.PostVersion(mattermost.Post{ID: first, Message: "sample"}),
		conversation.PostVersion(mattermost.Post{ID: second, Message: "second", EditAt: 123}),
	}
	e.FileScripts = &api.FileScripts{ExpectedBeforeRunSha256: attachments.Hash([]byte("previous command with installers\n")),
		ExpectedAfterRunSha256: sandbox.PreviousAfterRunSHA256, BeforeRun: before, AfterRun: after}
	if _, err = client.Submit(t.Context(), w, e, []conversation.InputMessage{{Text: "sample"}}, sid, "", previous); err != nil {
		t.Fatal(err)
	}
	var want *api.ModelRefusal
	if digest != "" {
		want = &api.ModelRefusal{RequestKey: uuid.MustParse(thread.Operation(first, "run", sid, previous)),
			Anchor: first, Revision: e.Revision, InputHash: attachments.Hash([]byte("sample")),
			Versions: []api.RefusedVersion{{ID: first, Sha256: e.Versions[0].Hash}, {ID: second, EditAt: 123, Sha256: e.Versions[1].Hash}}}
	}
	if !reflect.DeepEqual(claim.RefusalInput, want) {
		t.Fatal("signed reservation does not match the exact input versions")
	}
	for _, target := range [][2]string{{"", ""}, {sid, uuid.NewString()}} {
		if _, err = client.Submit(t.Context(), w, e, []conversation.InputMessage{{Text: "sample"}}, target[0], target[1], previous); err == nil {
			t.Fatal("script update outside CreateRun")
		}
	}
	e.FileScripts.AfterRun += "# changed"
	if _, err = client.Submit(t.Context(), w, e, []conversation.InputMessage{{Text: "sample"}}, sid, "", previous); err == nil {
		t.Fatal("sent a modified pair")
	}
	if !slices.Equal(calls, []string{"/api/v1/sessions", "/api/v1/sessions/" + sid + "/runs", agentcontract.FileScriptAttemptPath(uuid.MustParse(sid)), "/api/v1/sessions/" + sid + "/runs"}) {
		t.Fatal(calls)
	}
}

func TestFileScriptAttemptRequiresPermission(t *testing.T) {
	for _, response := range []string{`{"submit":false}`, `{}`, `{"submit":`, "lost", "denied"} {
		t.Run(response, func(t *testing.T) {
			sid := uuid.New()
			var claims, runs atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				if req.URL.Path != agentcontract.FileScriptAttemptPath(sid) {
					runs.Add(1)
					out.WriteHeader(http.StatusBadRequest)
					return
				}
				claims.Add(1)
				if req.Header.Get(agentcontract.AssignmentRequestHeader) != "" {
					t.Error("signed an unprotected claim")
				}
				switch response {
				case "lost":
					panic(http.ErrAbortHandler)
				case "denied":
					out.WriteHeader(http.StatusConflict)
				default:
					_, _ = io.WriteString(out, response)
				}
			}))
			defer server.Close()
			c, err := New(config.Config{MaxRequestBytes: 1 << 20, Orpheus: config.Endpoint{BaseURL: server.URL}}, "synthetic")
			if err != nil {
				t.Fatal(err)
			}
			env := conversation.Envelope{Anchor: "a", TriggerIDs: []string{"a", "b"},
				FileScripts: &api.FileScripts{BeforeRun: sandbox.BeforeRun(), AfterRun: sandbox.AfterRun()}}
			_, err = c.Submit(t.Context(), config.Workflow{}, env, []conversation.InputMessage{{Text: "sample"}}, sid.String(), "", "")
			if err == nil || claims.Load() != 1 || runs.Load() != 0 {
				t.Fatal("expected exactly one reservation and no run", claims.Load(), runs.Load(), err)
			}
		})
	}
}

type scriptTransport func(*http.Request) (*http.Response, error)

func (send scriptTransport) Do(req *http.Request) (*http.Response, error) { return send(req) }

func TestFileScriptAttemptOnlyWinnerSendsOnce(t *testing.T) {
	c, err := New(config.Config{MaxRequestBytes: 1 << 20, Orpheus: config.Endpoint{BaseURL: "https://core.invalid"}}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	sid := uuid.New()
	env := conversation.Envelope{Anchor: "a", TriggerIDs: []string{"a", "b"},
		FileScripts: &api.FileScripts{BeforeRun: sandbox.BeforeRun(), AfterRun: sandbox.AfterRun()}}
	var claims, runs atomic.Int32
	c.api.Client = scriptTransport(func(req *http.Request) (*http.Response, error) {
		defer func() { _ = req.Body.Close() }()
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			return nil, err
		}
		if req.GetBody != nil || req.Header.Get("Idempotency-Key") != env.Key().Operation("a", "run", sid.String(), "") {
			t.Error("rewindable request or different operation key")
		}
		if req.URL.Path == agentcontract.FileScriptAttemptPath(sid) {
			reply := fmt.Sprintf(`{"submit":%t}`, claims.Add(1) == 1)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply))}, nil
		}
		if req.URL.Path != "/api/v1/sessions/"+sid.String()+"/runs" {
			t.Error("unexpected operation")
		}
		runs.Add(1)
		return nil, io.ErrUnexpectedEOF // Lost response after receiving the body.
	})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := c.Submit(t.Context(), config.Workflow{}, env, []conversation.InputMessage{{Text: "sample"}}, sid.String(), "", "")
			results <- err
		}()
	}
	for range 2 {
		if <-results == nil {
			t.Error("lost response treated as acceptance")
		}
	}
	if claims.Load() != 2 || runs.Load() != 1 {
		t.Fatal("duplicate or missing CreateRun", claims.Load(), runs.Load())
	}
}

func TestServiceCatalogUsesCurrentCore(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/v1/services" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("wrong service catalog authority")
		}
		_ = json.NewEncoder(out).Encode(api.Services{Items: []api.Service{{Code: "space"}}})
	}))
	defer srv.Close()
	c, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: srv.URL}}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	list, err := c.ServiceCatalog(t.Context())
	if err != nil || len(list) != 1 || list[0].Code != "space" {
		t.Fatal("missing installed service", err)
	}
}

func TestPublishedDraftProtectedInstaller(t *testing.T) {
	w := config.Workflow{AgentID: "devkord", ParticipantRouting: true, HookTimeoutSeconds: 80, Access: &config.Access{
		ConnectorInput: true, LocalFiles: true, LocalFilesOriginal: true, ScopeContext: map[string]any{"policy_space_id": "devkord-members"},
	}}
	hooks := sessionHooks(w)
	if *hooks.BeforeRun != sandbox.ContinuationBeforeRun("") || *hooks.AfterRun != sandbox.LocalAfterRun() {
		t.Fatal("protected hook binding")
	}
	// Surviving sessions retain the old commands. No file migration or clean restart.
	previous := sandbox.LocalBeforeRun("")
	after := sandbox.LocalAfterRun()
	s := conversation.Session{Hooks: fileHooks(api.HooksConfiguration{BeforeRun: &previous, AfterRun: &after, TimeoutSeconds: 80})}
	if scripts, err := FileScriptUpdate(w, s); err != nil || scripts != nil {
		t.Fatalf("old session: %v", err)
	}
	legacyDraft := sandbox.DraftBeforeRun("")
	s.Hooks = fileHooks(api.HooksConfiguration{BeforeRun: &legacyDraft, AfterRun: &after, TimeoutSeconds: 80})
	if scripts, err := FileScriptUpdate(w, s); err != nil || scripts != nil {
		t.Fatalf("unchanged previous draft installer: %v", err)
	}
	for _, change := range []func(*config.Workflow){
		func(c *config.Workflow) { c.AgentID = "mark" },
		func(c *config.Workflow) { c.ParticipantRouting = false },
		func(c *config.Workflow) { c.Access.LocalFilesOriginal = false },
		func(c *config.Workflow) {
			c.Access.ScopeContext = map[string]any{"policy_space_id": "devkord-employee"}
		},
	} {
		other := w
		a := *w.Access
		other.Access = &a
		change(&other)
		if *sessionHooks(other).BeforeRun != previous {
			t.Fatal("other workflow changed")
		}
	}
}
