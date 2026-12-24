package orpheus

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/sandbox"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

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
