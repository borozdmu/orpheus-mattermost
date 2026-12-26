package orpheus

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/sandbox"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

func TestSkillBundleRefusalInput(t *testing.T) {
	const secret = "synthetic-mattermost-assignment-test-only"
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", secret)
	c, err := New(config.Config{MaxRequestBytes: 1 << 20, Orpheus: config.Endpoint{BaseURL: "https://core.invalid"}}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	sid, previous := uuid.New(), uuid.NewString()
	first, second, contextID := strings.Repeat("a", 26), strings.Repeat("b", 26), strings.Repeat("c", 26)
	digest := strings.Repeat("d", 64)
	w := config.Workflow{AgentID: "finance", ParticipantRouting: true, SkillBundleSHA256: digest,
		EffectiveRevision: "release:" + strings.Repeat("e", 64) + ":skills:" + digest}
	before, after := fileCommands(digest)
	e := conversation.Envelope{
		Source: "source", Workflow: "finance", Channel: "room", Root: contextID, Anchor: first,
		Revision: w.EffectiveRevision, TriggerIDs: []string{first, second}, ContextIDs: []string{contextID},
		Versions: []conversation.Version{
			{ID: second, EditedAt: 123, Hash: attachments.Hash([]byte("edited"))},
			{ID: contextID, Hash: attachments.Hash([]byte("context"))},
			{ID: first, Hash: attachments.Hash([]byte("original"))},
		},
		FileScripts: &api.FileScripts{BeforeRun: before, AfterRun: after},
		Request:     attachments.Request{Files: []attachments.InputFile{{PostID: second, FileID: "attachment", Name: "private.pdf"}}},
	}
	messages := []conversation.InputMessage{{Text: "контекст\n"}, {Text: "вопрос <1>"}, {Text: "ещё один"}}
	actor := agentcontract.Principal{Namespace: "mm", ID: "owner", PrincipalID: "42"}
	a := agentcontract.Assignment{
		Schema: agentcontract.Version, Agent: w.AgentID, ContinuousRun: true, InvocationID: e.Key().Invocation(first),
		Author: actor, Readers: []agentcontract.Principal{actor}, Confirmation: agentcontract.Confirmation{ObservedAt: time.Now().UTC()},
		Delivery: agentcontract.Route{Connector: "mattermost", Source: e.Source, Chat: e.Channel, Thread: e.Root, Message: first},
		Audience: agentcontract.Audience{Kind: "exact", Instance: e.Source, ChannelID: e.Channel, ChannelType: "P", Complete: true},
		Text:     "контекст\n\n\nвопрос <1>\n\nещё один", Attachments: []agentcontract.Attachment{{ID: "attachment", Name: "private.pdf"}},
	}
	if err := a.Seal(secret); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	e.AccessContext = &api.AccessContext{Assignment: new(json.RawMessage(raw)), InvocationID: a.InvocationID}
	key := uuid.MustParse(e.Key().Operation(first, "run", sid.String(), previous))
	expected := &api.ModelRefusal{
		RequestKey: key, Anchor: first, Revision: e.Revision, InputHash: attachments.Hash([]byte("контекст\nвопрос <1>ещё один")),
		Versions: []api.RefusedVersion{
			{ID: first, Sha256: e.Versions[2].Hash},
			{ID: second, EditAt: 123, Sha256: e.Versions[0].Hash},
		},
	}
	for _, mode := range []string{"participant skill", "reserved then unavailable", "reserved then conflict", "files only", "other route"} {
		t.Run(mode, func(t *testing.T) {
			workflow, env, want := w, e, expected
			switch mode {
			case "files only":
				workflow.SkillBundleSHA256 = ""
				workflow.EffectiveRevision, _, _ = strings.Cut(e.Revision, ":skills:")
				env.Revision = workflow.EffectiveRevision
				env.FileScripts = &api.FileScripts{BeforeRun: sandbox.BeforeRun(), AfterRun: sandbox.AfterRun()}
				want = nil
			case "other route":
				workflow.ParticipantRouting = false
				want = nil
			}
			calls := 0
			var reservedHash string
			c.api.Client = scriptTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				defer func() { _ = req.Body.Close() }()
				body, err := io.ReadAll(req.Body)
				if err != nil || req.GetBody != nil ||
					req.Header.Get("Idempotency-Key") != key.String() ||
					!agentcontract.VerifyAssignmentRequest(secret, req.URL.Path, key, sha256.Sum256(body), req.Header.Get(agentcontract.AssignmentRequestHeader)) {
					t.Fatal("expected a signed, non-replayable request")
				}
				if calls == 2 && strings.HasPrefix(mode, "reserved then ") {
					if req.URL.Path != "/api/v1/sessions/"+sid.String()+"/runs" || attachments.Hash(body) != reservedHash ||
						bytes.Contains(body, []byte(`"refusal_input"`)) {
						t.Fatal("reservation did not bind the exact original run")
					}
					if mode == "reserved then conflict" {
						return &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"file_script_attempt_conflict"}}`))}, nil
					}
					return &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"session_unavailable"}}`))}, nil
				}
				if calls != 1 || req.URL.Path != agentcontract.FileScriptAttemptPath(sid) {
					t.Fatal("unexpected submission")
				}
				var claim api.FileScriptClaim
				if json.Unmarshal(body, &claim) != nil || len(claim.RequestSha256) != 64 {
					t.Fatal("missing reservation digest")
				}
				// Compare the entire wire body, including omission of reason and any extra fields.
				wire, err := json.Marshal(api.FileScriptClaim{Anchor: first, TriggerPostIds: []string{first, second},
					RequestSha256: claim.RequestSha256, RefusalInput: want})
				if err != nil || !bytes.Equal(body, wire) {
					t.Fatal("incorrect refusal input or unexpected data in reservation")
				}
				if strings.HasPrefix(mode, "reserved then ") {
					reservedHash = claim.RequestSha256
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"submit":true}`))}, nil
				}
				return &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"file_script_attempt_conflict"}}`))}, nil
			})
			_, err := c.Submit(t.Context(), workflow, env, messages, sid.String(), "", previous)
			switch mode {
			case "reserved then conflict":
				if err == nil || Code(err) != "" || calls != 2 {
					t.Fatal("unconfirmed run must not become a terminal refusal", err, calls)
				}
			case "reserved then unavailable":
				if Code(err) != "session_unavailable" || calls != 2 {
					t.Fatal("expected a single reserved run followed by refusal", err)
				}
			default:
				if Code(err) != "file_script_attempt_conflict" || calls != 1 {
					t.Fatal("refusal must stop submission after the claim", err)
				}
			}
		})
	}
	c.api.Client = scriptTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("unconfirmed input reached the transport")
		return nil, nil
	})
	if _, err := c.Submit(t.Context(), w, e, messages, sid.String(), "", ""); err == nil {
		t.Fatal("missing previous run cannot be reconciled")
	}
	for name, edit := range map[string]func(*conversation.Envelope){
		"missing assignment": func(v *conversation.Envelope) { v.AccessContext = nil },
		"wrong route":        func(v *conversation.Envelope) { v.Channel = "other" },
		"wrong revision":     func(v *conversation.Envelope) { v.Revision = "other:" + v.Revision },
		"wrong anchor":       func(v *conversation.Envelope) { v.TriggerIDs = []string{second, first} },
		"duplicate trigger":  func(v *conversation.Envelope) { v.TriggerIDs = []string{first, first} },
		"missing version":    func(v *conversation.Envelope) { v.Versions = v.Versions[1:] },
		"duplicate version":  func(v *conversation.Envelope) { v.Versions = append(v.Versions, v.Versions[0]) },
		"invalid edit":       func(v *conversation.Envelope) { v.Versions[0].EditedAt = -1 },
		"invalid hash":       func(v *conversation.Envelope) { v.Versions[0].Hash = strings.Repeat("A", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := e
			bad.Versions = append([]conversation.Version(nil), e.Versions...)
			edit(&bad)
			if _, err := c.Submit(t.Context(), w, bad, messages, sid.String(), "", previous); err == nil {
				t.Fatal("accepted unconfirmed input")
			}
		})
	}
}

func TestSkillBundleClaimConflict(t *testing.T) {
	c, err := New(config.Config{MaxRequestBytes: 1 << 20, Orpheus: config.Endpoint{BaseURL: "https://core.invalid"}}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	sid := uuid.New()
	w := config.Workflow{SkillBundleSHA256: strings.Repeat("a", 64)}
	before, after := fileCommands(w.SkillBundleSHA256)
	env := conversation.Envelope{Anchor: "a", TriggerIDs: []string{"a"},
		FileScripts: &api.FileScripts{BeforeRun: before, AfterRun: after}}
	for _, status := range []int{409, 503} {
		calls := 0
		c.api.Client = scriptTransport(func(req *http.Request) (*http.Response, error) {
			_ = req.Body.Close()
			calls++
			if req.URL.Path != agentcontract.FileScriptAttemptPath(sid) {
				t.Fatal("run sent after a refused reservation")
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"file_script_attempt_conflict"}}`))}, nil
		})
		_, err = c.Submit(t.Context(), w, env, []conversation.InputMessage{{Text: "sample"}}, sid.String(), "", "")
		if err == nil || calls != 1 || (Code(err) == "file_script_attempt_conflict") != (status == 409) {
			t.Fatal("reservation outcome misclassified", status, err)
		}
	}
}

func TestSkillBundleCommands(t *testing.T) {
	t.Setenv("ORPHEUS_BASE_URL", "http://orpheus:8080")
	t.Setenv("WORKFLOWS_DIR", "../../workflows")
	old, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	base := old.Workflows[0]
	text, err := os.ReadFile("../../workflows/assistant.md")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	hash := strings.Repeat("a", 64)
	settings := "sandbox_template: new\nskill_bundle_sha256: " + hash + "\ncompatible_sandbox_templates: [" + base.SandboxTemplate + "]"
	body := strings.Replace(string(text), "sandbox_template: "+base.SandboxTemplate, settings, 1)
	if err := os.WriteFile(filepath.Join(dir, "assistant.md"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKFLOWS_DIR", dir)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	w := cfg.Workflows[0]
	fresh := sessionHooks(w)
	prefix := "#!/bin/sh\n# orpheus-skills-sha256=" + hash + "\n"
	if *fresh.BeforeRun != prefix+strings.TrimPrefix(sandbox.BeforeRun(), "#!/bin/sh\n") || *fresh.AfterRun != prefix+strings.TrimPrefix(sandbox.AfterRun(), "#!/bin/sh\n") {
		t.Fatal("wrong fresh session commands")
	}
	current := fileHooks(api.HooksConfiguration{BeforeRun: fresh.BeforeRun, AfterRun: fresh.AfterRun, TimeoutSeconds: w.HookTimeoutSeconds})
	s := conversation.Session{SandboxTemplate: w.SandboxTemplate, Revision: w.EffectiveRevision, LastRunRevision: w.EffectiveRevision, Hooks: current}
	if pair, err := FileScriptUpdate(w, s); err != nil || pair != nil {
		t.Fatal("updated a fresh session", err)
	}
	s.SandboxTemplate, s.Revision = base.SandboxTemplate, base.EffectiveRevision
	if pair, err := FileScriptUpdate(w, s); err != nil || pair != nil {
		t.Fatal("repeated accepted update", err)
	}
	s.LastRunRevision = base.EffectiveRevision
	if pair, err := FileScriptUpdate(w, s); err != nil || pair != nil {
		t.Fatal("repeated the installed pair on the old template", err)
	}
	s.Hooks.Before = attachments.Hash([]byte(sandbox.BeforeRun()))
	s.Hooks.After = attachments.Hash([]byte(sandbox.AfterRun()))
	s.FileScriptRefresh = true
	s.FileScriptAttempts = &[]api.FileScriptAttempt{}
	for name, edit := range map[string]func(*conversation.Session){
		"unknown template":      func(s *conversation.Session) { s.SandboxTemplate = "elsewhere" },
		"unknown last revision": func(s *conversation.Session) { s.LastRunRevision = "other" },
		"wrong before":          func(s *conversation.Session) { s.Hooks.Before = current.Before },
		"wrong after":           func(s *conversation.Session) { s.Hooks.After = current.After },
		"old core":              func(s *conversation.Session) { s.FileScriptRefresh = false },
		"no journal":            func(s *conversation.Session) { s.FileScriptAttempts = nil },
		"timeout":               func(s *conversation.Session) { s.Hooks.TimeoutSeconds++ },
		"extra hook":            func(s *conversation.Session) { s.Hooks.Other = true },
		"missing first command": func(s *conversation.Session) {
			s.Services = []string{"kord"}
			s.Hooks.Before = attachments.Hash([]byte("with installer"))
		},
		"unknown first command": func(s *conversation.Session) {
			s.Services = []string{"kord"}
			s.Hooks.ConnectorBefore = attachments.Hash([]byte("unknown"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := s
			edit(&bad)
			if pair, err := FileScriptUpdate(w, bad); err == nil || pair != nil {
				t.Fatal("unsafe update")
			}
		})
	}
	const previous = "1:9c96d108040d6bbad9e06ed69f350cc3c3fce0730c649260852ab302d399747c"
	s.Revision, s.LastRunRevision = previous, previous
	s.Hooks.Before, s.Hooks.After = sandbox.PreviousBeforeRunSHA256, sandbox.PreviousAfterRunSHA256
	pair, err := FileScriptUpdate(w, s)
	if err != nil || pair == nil || pair.ExpectedBeforeRunSha256 != s.Hooks.Before || pair.ExpectedAfterRunSha256 != s.Hooks.After ||
		pair.BeforeRun != *fresh.BeforeRun || pair.AfterRun != *fresh.AfterRun {
		t.Fatal("previous file release cannot advance", err)
	}
}
