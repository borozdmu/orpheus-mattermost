package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
)

// No account mapping, directory, credentials or receiver process.
const cxBinding = `---
id: cx-dynamic-test
role_ref: ../agents/role.json
participant_routing: true
mattermost: {base_url: "https://MM.example.invalid/", token_env: UNUSED_MM_CREDENTIAL}
reconcile_from: "2026-01-01T00:00:00Z"
private_channels: true
link_expansion: {enabled: false}
access_context:
  namespace: mattermost:example
  bot_id: bbbbbbbbbbbbbbbbbbbbbbbbbb
  verify_account_cards: true
  scope_context: {agent_id: cxassist, policy_space_id: example-space}
  identity_projection: {actor_field: actor_user_id, audience_field: reader_user_ids}
---
`
const cxRole = `{"schema":"corporate-agent.v1","id":"cxassist","revision":"sample-r1","profile":"sample","sandbox_template":"sample","instructions":"Synthetic role.","services":["kord"],"run_timeout_seconds":3600,"max_session_tokens":100000,"max_concurrent_runs":3}`
const cxInput = `{"source":"d512201decf7520ab006ffd2912ef835","bot_id":"bbbbbbbbbbbbbbbbbbbbbbbbbb","chat":"cccccccccccccccccccccccccc","channel_type":"P","policy_space_id":"example-space"}`

func cxFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"workflows", "agents"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("WORKFLOWS_DIR", filepath.Join(root, "workflows"))
	t.Setenv("ORPHEUS_BASE_URL", "https://core.example.invalid")
	t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
	cxWrite(t, root, "workflows/cx.md", cxBinding)
	cxWrite(t, root, "agents/role.json", cxRole)
	return root
}

func cxWrite(t *testing.T, root, file, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, file), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func cxCheck(t *testing.T, request, want string) {
	t.Helper()
	var out bytes.Buffer
	err := checkCXAssistRoute(strings.NewReader(request), &out)
	expected, _ := json.Marshal(map[string]any{"EffectiveRevision": want, "match": want != ""})
	if (err == nil) != (want != "") || out.String() != string(expected)+"\n" {
		t.Fatalf("unexpected result: %q, error %v", out.String(), err)
	}
}

func TestCXAssistDynamicRevision(t *testing.T) {
	root := cxFixture(t)
	var previous string
	for _, role := range []string{cxRole, strings.Replace(cxRole, "Synthetic role.", "Different instructions.", 1)} {
		cxWrite(t, root, "agents/role.json", role)
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		w, err := cfg.Route(strings.Repeat("c", 26), "P")
		if err != nil || w == nil || !w.ParticipantRouting || len(w.Access.IdentityProjection.Subjects) != 0 ||
			!strings.HasPrefix(w.EffectiveRevision, "sample-r1:") || previous == w.EffectiveRevision {
			t.Fatal("expected an updated dynamic route for the private channel")
		}
		cxCheck(t, cxInput, w.EffectiveRevision)
		previous = w.EffectiveRevision
	}
}

func TestCXAssistChecksInstallationAndChannel(t *testing.T) {
	root := cxFixture(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	want := cfg.Workflows[0].EffectiveRevision
	// A second bot on the same host is independent. A second connection
	// claiming the same Source is ambiguous even for identical role text.
	second := strings.NewReplacer("cx-dynamic-test", "other-bot", "UNUSED_MM_CREDENTIAL", "OTHER_REF").Replace(cxBinding)
	cxWrite(t, root, "workflows/other.md", strings.Replace(second, strings.Repeat("b", 26), strings.Repeat("d", 26), 1))
	cxCheck(t, cxInput, want)
	cxWrite(t, root, "workflows/other.md", second)
	cxCheck(t, cxInput, "")
	// An explicit channel owner takes precedence over the generic participant role.
	cxWrite(t, root, "workflows/other.md", `---
id: reserved
revision: example
profile: sample
sandbox_template: sample
mattermost: {base_url: "https://mm.example.invalid", token_env: UNUSED_MM_CREDENTIAL}
reconcile_from: "2026-01-01T00:00:00Z"
private_channels: true
include_ids: ["cccccccccccccccccccccccccc"]
---
Reserved.
`)
	cfg, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	w, err := cfg.Route(strings.Repeat("c", 26), "P")
	if err != nil || w == nil || w.ID != "reserved" {
		t.Fatal("missing explicit owner")
	}
	cxCheck(t, cxInput, "")
}

func TestCXAssistRejectsMismatchesWithoutEcho(t *testing.T) {
	root := cxFixture(t)
	for _, input := range []string{
		strings.Replace(cxInput, "d512201d", "1512201d", 1),
		strings.Replace(cxInput, "bbbb", "xxxx", 1),
		strings.Replace(cxInput, "example-space", "different", 1),
		strings.Replace(cxInput, `"P"`, `"O"`, 1),
		strings.Replace(cxInput, "cccc", "", 1),
		strings.Replace(cxInput, "{", `{"chat":"unexpected",`, 1),
		strings.Replace(cxInput, "{", `{"subjects":[],`, 1),
		cxInput + " {}", cxInput + strings.Repeat(" ", 8192), "{}",
	} {
		cxCheck(t, input, "")
	}
	t.Setenv("ORPHEUS_LIVE_AUDIENCE", "false")
	cxCheck(t, cxInput, "")
	t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
	for _, declaration := range []string{"draining: true", "unexpected: do-not-echo"} {
		cxWrite(t, root, "workflows/cx.md", strings.Replace(cxBinding, "---\n", "---\n"+declaration+"\n", 1))
		cxCheck(t, cxInput, "")
	}
	cxWrite(t, root, "workflows/cx.md", cxBinding)
	cxWrite(t, root, "agents/role.json", strings.Replace(cxRole, `"kord"`, `"other"`, 1))
	cxCheck(t, cxInput, "")
}
