package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func example(t *testing.T, changes map[string]string) (Config, error) {
	t.Helper()
	env := map[string]string{
		"ORPHEUS_BASE_URL": "http://orpheus:8080",
		"WORKFLOWS_DIR":    "../../workflows",
	}
	maps.Copy(env, changes)
	return load(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
}
func workflowText(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../workflows/assistant.md")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
func writeWorkflow(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}
func TestExampleAndRouting(t *testing.T) {
	c, e := example(t, nil)
	if e != nil {
		t.Fatal(e)
	}
	if c.KeepUnroutedPrivateMemberships {
		t.Fatal("default must leave unrouted private channels")
	}
	if !strings.Contains(c.Workflows[0].Instructions, "view_image") || c.HTTPTimeout.Value().Seconds() != 30 || c.Workflows[0].MessageBatchWindow.Value() != 0 {
		t.Fatal("workflow body or defaults missing")
	}
	w, e := c.Route("bbbbbbbbbbbbbbbbbbbbbbbbbb", "O")
	if e != nil || w == nil || w.ID != "assistant" {
		t.Fatal(w, e)
	}
	w, e = c.Route("bbbbbbbbbbbbbbbbbbbbbbbbbb", "P")
	if e != nil || w != nil {
		t.Fatal("private channel enabled")
	}
	special := c.Workflows[0]
	special.ID = "special"
	special.IncludeIDs = []string{"bbbbbbbbbbbbbbbbbbbbbbbbbb"}
	c.Workflows = append(c.Workflows, special)
	w, e = c.Route(special.IncludeIDs[0], "O")
	if e != nil || w.ID != "special" {
		t.Fatal(w, e)
	}
	w, e = c.Route(special.IncludeIDs[0], "P")
	if e != nil || w != nil {
		t.Fatal("include_ids enabled a private channel without private_channels")
	}
}
func TestMessageBatchWindow(t *testing.T) {
	base := workflowText(t)
	for _, tc := range []struct {
		name, value string
		want        time.Duration
		valid       bool
	}{
		{name: "bare zero", value: "0", valid: true},
		{name: "duration zero", value: "0s", valid: true},
		{name: "positive", value: "2s", want: 2 * time.Second, valid: true},
		{name: "negative", value: "-1ms"},
		{name: "submillisecond", value: "500us"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeWorkflow(t, dir, "assistant.md", strings.Replace(base, "---\n", "---\nmessage_batch_window: "+tc.value+"\n", 1))
			cfg, err := example(t, map[string]string{"WORKFLOWS_DIR": dir})
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
				if got := cfg.Workflows[0].MessageBatchWindow.Value(); got != tc.want {
					t.Fatalf("window = %v; want %v", got, tc.want)
				}
			} else if err == nil {
				t.Fatal("invalid batch window accepted")
			}
		})
	}
}
func TestAutoContinueStaysOffUntilAWorkflowEnablesIt(t *testing.T) {
	cfg, err := example(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	var baseline Workflow
	for _, w := range cfg.Workflows {
		if w.AutoContinueSingleHumanThreads == nil || *w.AutoContinueSingleHumanThreads {
			t.Fatal("continuation enabled without a workflow setting", w.ID)
		}
		if w.ID == "assistant" {
			baseline = w
		}
	}
	dir := t.TempDir()
	text := strings.Replace(workflowText(t), "revision: \"1\"\n", "revision: \"1\"\nauto_continue_single_human_threads: true\n", 1)
	writeWorkflow(t, dir, "assistant.md", text)
	if _, err = example(t, map[string]string{"WORKFLOWS_DIR": dir}); err == nil {
		t.Fatal("enabled continuation without AUTO_CONTINUE_FROM")
	}
	if _, err = example(t, map[string]string{"WORKFLOWS_DIR": dir, "AUTO_CONTINUE_FROM": "2026-12-11T07:00:00+03:00"}); err == nil {
		t.Fatal("non-UTC cutoff accepted")
	}
	enabled, err := example(t, map[string]string{"WORKFLOWS_DIR": dir, "AUTO_CONTINUE_FROM": "2026-12-11T07:00:00Z"})
	if err != nil || enabled.Workflows[0].AutoContinueSingleHumanThreads == nil || !*enabled.Workflows[0].AutoContinueSingleHumanThreads {
		t.Fatal("explicit continuation was not accepted", err)
	}
	if !enabled.AutoContinueFrom.Equal(time.Date(2026, 12, 11, 7, 0, 0, 0, time.UTC)) {
		t.Fatal("cutoff was not kept", enabled.AutoContinueFrom)
	}
	if baseline.ID != "assistant" || enabled.Workflows[0].EffectiveRevision != baseline.EffectiveRevision {
		t.Fatal("continuation setting rotated the session")
	}
}
func TestTriggerNamesStayOutOfTheSessionRevision(t *testing.T) {
	base := workflowText(t)
	dir := t.TempDir()
	writeWorkflow(t, dir, "assistant.md", base)
	plain, err := example(t, map[string]string{"WORKFLOWS_DIR": dir})
	if err != nil {
		t.Fatal(err)
	}
	writeWorkflow(t, dir, "assistant.md", strings.Replace(base, "profile: default\n", "profile: default\ntrigger_names: [Финн, Финя, Финни, Финсик]\n", 1))
	named, err := example(t, map[string]string{"WORKFLOWS_DIR": dir})
	if err != nil || !named.Workflows[0].HasTriggerNames() {
		t.Fatal("finance names were not accepted", err)
	}
	if named.Workflows[0].EffectiveRevision != plain.Workflows[0].EffectiveRevision {
		t.Fatal("names rotated the session")
	}
	writeWorkflow(t, dir, "assistant.md", strings.Replace(base, "profile: default\n", "profile: default\ntrigger_names: [1]\n", 1))
	if _, err = example(t, map[string]string{"WORKFLOWS_DIR": dir}); err == nil {
		t.Fatal("non-string name accepted")
	}
}
func TestInvalidEnvironment(t *testing.T) {
	for _, change := range []map[string]string{
		{"ORPHEUS_BASE_URL": "https://user:private-token@example.com"},
		{"HTTP_TIMEOUT": "private-token"}, {"HTTP_TIMEOUT": "0s"},
		{"MAX_REQUEST_BYTES": "private-token"}, {"MAX_REQUEST_BYTES": "0"},
		{"MAX_PARALLEL_THREADS": "129"}, {"WORKFLOWS_DIR": ""},
		{"MATTERMOST_LEAVE_UNROUTED_PRIVATE_CHANNELS": "unknown"},
		{"WORKFLOWS_DIR": "/missing"}, {"LISTEN_ADDR": ""},
	} {
		c, err := example(t, change)
		if err == nil || len(c.Workflows) != 0 {
			t.Fatalf("invalid ENV accepted: %v", change)
		}
		if strings.Contains(err.Error(), "private-token") {
			t.Fatal("secret leaked in error")
		}
	}
	c, err := example(t, map[string]string{"MAX_PARALLEL_THREADS": "3", "HTTP_TIMEOUT": "45s"})
	if err != nil || c.MaxParallelThreads != 3 || c.HTTPTimeout.Value().Seconds() != 45 {
		t.Fatal(c, err)
	}
}
func TestKeepPrivateMemberships(t *testing.T) {
	c, err := example(t, map[string]string{"MATTERMOST_LEAVE_UNROUTED_PRIVATE_CHANNELS": "false"})
	if err != nil || !c.KeepUnroutedPrivateMemberships {
		t.Fatal("could not preserve private memberships", err)
	}
}
func TestInvalidFrontMatter(t *testing.T) {
	base := workflowText(t)
	for name, body := range map[string]string{
		"missing":            "id: assistant\n",
		"unclosed":           "---\nid: assistant\n",
		"empty":              "---\n---\nbody",
		"unknown":            strings.Replace(base, "---\n", "---\nunknown: private-token\n", 1),
		"nested unknown":     strings.Replace(base, "mattermost:\n", "mattermost:\n  unknown: private-token\n", 1),
		"duplicate":          strings.Replace(base, "---\n", "---\nid: private-token\n", 1),
		"type":               strings.Replace(base, "---\n", "---\nfiles:\n  max_per_post: private-token\n", 1),
		"limit":              strings.Replace(base, "---\n", "---\nfiles:\n  max_per_post: 101\n", 1),
		"duration":           strings.Replace(base, "---\n", "---\nmessage_batch_window: private-token\n", 1),
		"cutover":            strings.Replace(base, "2026-09-23T00:00:00Z", "yesterday", 1),
		"application config": strings.Replace(base, "---\n", "---\nlisten: ':8081'\n", 1),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeWorkflow(t, dir, "bad.md", body)
			c, err := example(t, map[string]string{"WORKFLOWS_DIR": dir})
			if err == nil || len(c.Workflows) != 0 {
				t.Fatal("invalid workflow accepted")
			}
			if strings.Contains(err.Error(), "private-token") {
				t.Fatal("secret leaked in error")
			}
		})
	}
}
func TestFileCountLimits(t *testing.T) {
	base := workflowText(t)
	for _, field := range []string{"max_per_post", "max_output_files"} {
		for _, value := range []int{-1, 0, 1, 5, 6, 20, 100, 101} {
			t.Run(fmt.Sprintf("%s/%d", field, value), func(t *testing.T) {
				dir := t.TempDir()
				body := strings.Replace(base, "---\n", fmt.Sprintf("---\nfiles:\n  %s: %d\n", field, value), 1)
				writeWorkflow(t, dir, "assistant.md", body)
				cfg, err := example(t, map[string]string{"WORKFLOWS_DIR": dir})
				if value < 0 || value > 100 {
					if err == nil {
						t.Fatal("invalid file count accepted")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				got := cfg.Workflows[0].Files.MaxPerPost
				if field == "max_output_files" {
					got = cfg.Workflows[0].Files.MaxOutputFiles
				}
				want := value
				if want == 0 {
					want = 5
				}
				if got != want {
					t.Fatalf("file count = %d; want %d", got, want)
				}
			})
		}
	}
}
func TestDirectoryAndAtomicReload(t *testing.T) {
	base := workflowText(t)
	dir := t.TempDir()
	if _, err := example(t, map[string]string{"WORKFLOWS_DIR": dir}); err == nil {
		t.Fatal("empty directory accepted")
	}
	writeWorkflow(t, dir, "z.md", base)
	for _, name := range []string{".hidden.md", "#scratch.md", "editor.md~", "editor.md.tmp", "config.txt"} {
		writeWorkflow(t, dir, name, "bad")
	}
	if err := os.Mkdir(filepath.Join(dir, "nested.md"), 0700); err != nil {
		t.Fatal(err)
	}
	c, err := example(t, map[string]string{"WORKFLOWS_DIR": dir})
	if err != nil || len(c.Workflows) != 1 {
		t.Fatal(c, err)
	}
	second := strings.Replace(base, "id: assistant", "id: specialized", 1)
	second = strings.Replace(second, "---\n", "---\ninclude_ids: [bbbbbbbbbbbbbbbbbbbbbbbbbb]\n", 1)
	writeWorkflow(t, dir, "a.md", strings.ReplaceAll(second, "\n", "\r\n"))
	c, err = example(t, map[string]string{"WORKFLOWS_DIR": dir})
	if err != nil || len(c.Workflows) != 2 || c.Workflows[0].ID != "specialized" {
		t.Fatal(c, err)
	}
	writeWorkflow(t, dir, "a.md", base)
	if c, err = example(t, map[string]string{"WORKFLOWS_DIR": dir}); err == nil || len(c.Workflows) != 0 {
		t.Fatal("partial config or duplicate accepted")
	}
	writeWorkflow(t, dir, "a.md", "bad")
	if c, err = example(t, map[string]string{"WORKFLOWS_DIR": dir}); err == nil || len(c.Workflows) != 0 {
		t.Fatal("partial config accepted")
	}
}
func TestRevisionTracksInstructionsAndPolicy(t *testing.T) {
	base := workflowText(t)
	dir := t.TempDir()
	revision := func(body string) string {
		t.Helper()
		writeWorkflow(t, dir, "assistant.md", body)
		c, err := example(t, map[string]string{"WORKFLOWS_DIR": dir})
		if err != nil {
			t.Fatal(err)
		}
		return c.Workflows[0].EffectiveRevision
	}
	initial := revision(base)
	if revision(base+"\nAdditional instructions.") == initial {
		t.Fatal("body change ignored")
	}
	if revision(strings.Replace(base, "---\n", "---\nrun_timeout_seconds: 4000\n", 1)) == initial {
		t.Fatal("policy change ignored")
	}
	for _, setting := range []string{"draining: true", "poll_interval: 40s", "private_channels: true", "message_batch_window: 3s", "include_ids: [aaaaaaaaaaaaaaaaaaaaaaaaaa]", "trigger_bot_ids: [bbbbbbbbbbbbbbbbbbbbbbbbbb]"} {
		if revision(strings.Replace(base, "---\n", "---\n"+setting+"\n", 1)) != initial {
			t.Fatal("operational change rotated session")
		}
	}
	c, err := example(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	original := c.Workflows[0].EffectiveRevision
	if err := c.validate(); err != nil || c.Workflows[0].EffectiveRevision != original {
		t.Fatal("revision is not stable", err)
	}
}

func TestPreviousFileRevisionRequiresSameWorkflow(t *testing.T) {
	// Captured before the file hooks changed, including the credential-free
	// local initializer in the second workflow.
	const old = "1:9c96d108040d6bbad9e06ed69f350cc3c3fce0730c649260852ab302d399747c"
	const local = "1:f4484297491322c9796c91659d5e18cf134e129799447fd749034fd2074c3c9d"
	c, err := example(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := c.Workflows[0]
	if !w.PreviousFileRevision(old) || w.RetainsRevision(old) || w.PreviousFileRevision(w.EffectiveRevision) || w.PreviousFileRevision(old+"x") {
		t.Fatal("previous file revision confused with normal admission")
	}
	for name, change := range map[string]func(*Workflow){
		"instructions": func(w *Workflow) { w.Instructions += " changed" },
		"profile":      func(w *Workflow) { w.Profile = "changed" },
		"template":     func(w *Workflow) { w.SandboxTemplate = "changed" },
		"timeout":      func(w *Workflow) { w.HookTimeoutSeconds++ },
		"limits":       func(w *Workflow) { w.Files.MaxOutputBytes-- },
		"services":     func(w *Workflow) { w.Services = []string{"changed"} },
		"revision":     func(w *Workflow) { w.Revision += "a" },
	} {
		c.Workflows[0] = w
		change(&c.Workflows[0])
		if err := c.validate(); err != nil || c.Workflows[0].PreviousFileRevision(old) {
			t.Errorf("%s: wrong revision or invalid fixture: %v", name, err)
		}
	}
	c, protected := localProviderWorkflow(t)
	if err := c.validate(); err != nil || !protected.PreviousFileRevision(local) {
		t.Fatal("lost unchanged local hooks", err)
	}
	protected.Access.IdentityProjection.Subjects["hhhhhhhhhhhhhhhhhhhhhhhhhh"] = SubjectID("43")
	if err := c.validate(); err != nil || protected.PreviousFileRevision(local) {
		t.Fatal("changed user mapping retained the previous session", err)
	}
}

func TestWorkflowEnvironmentReferences(t *testing.T) {
	base := workflowText(t)
	dir := t.TempDir()
	loadRefs := func(setting string) (Config, error) {
		t.Helper()
		writeWorkflow(t, dir, "assistant.md", strings.Replace(base, "---\n", "---\n"+setting+"\n", 1))
		return example(t, map[string]string{"WORKFLOWS_DIR": dir})
	}
	initial, err := loadRefs("env_from: []")
	if err != nil {
		t.Fatal(err)
	}
	// Names are worker references: these variables need not exist in the connector.
	configured, err := loadRefs("env_from: [WORKER_TOKEN_Z, WORKER_TOKEN_A]")
	if err != nil {
		t.Fatal(err)
	}
	w := configured.Workflows[0]
	if !slices.Equal(w.EnvFrom, []string{"WORKER_TOKEN_A", "WORKER_TOKEN_Z"}) || w.EffectiveRevision == initial.Workflows[0].EffectiveRevision {
		t.Fatal("environment references were not normalized or did not rotate the session")
	}
	reordered, err := loadRefs("env_from: [WORKER_TOKEN_A, WORKER_TOKEN_Z]")
	if err != nil || reordered.Workflows[0].EffectiveRevision != w.EffectiveRevision {
		t.Fatal("reference order changed the revision", err)
	}
	for _, setting := range []string{
		"env_from: [WORKER_TOKEN_A, WORKER_TOKEN_A]",
		"env_from: [private-token]",
		"env_from: ['']",
		"env_from: private-token",
		"env_from: {WORKER_TOKEN_A: private-token}",
	} {
		t.Run(setting, func(t *testing.T) {
			_, err := loadRefs(setting)
			if err == nil || strings.Contains(err.Error(), "private-token") {
				t.Fatal("invalid references accepted or values leaked", err)
			}
		})
	}
}

func TestMattermostSettingsBelongToWorkflow(t *testing.T) {
	base := workflowText(t)
	for _, bad := range []string{
		strings.Replace(base, "base_url: https://chat.example.com", "base_url: https://user:private-token@chat.example.com", 1),
		strings.Replace(base, "token_env: MATTERMOST_BOT_TOKEN", "token_env: bad-name", 1),
		strings.Replace(base, "mattermost:\n", "mattermost:\n  expected_bot_id: aaaaaaaaaaaaaaaaaaaaaaaaaa\n", 1),
	} {
		dir := t.TempDir()
		writeWorkflow(t, dir, "bad.md", bad)
		if _, err := example(t, map[string]string{"WORKFLOWS_DIR": dir}); err == nil {
			t.Fatal("invalid workflow connection accepted")
		}
	}
	cfg, err := example(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	first := cfg.Workflows[0]
	other := first
	other.ID = "other"
	other.Mattermost.BaseURL = "https://other.example.com"
	cfg.Workflows = append(cfg.Workflows, other)
	if err := cfg.validate(); err != nil {
		t.Fatal("independent generic routes rejected", err)
	}
	if len(cfg.Groups()) != 2 {
		t.Fatal("independent connections merged")
	}
	other.ID = "same-source"
	other.Mattermost = first.Mattermost
	cfg.Workflows = []Workflow{first, other}
	if err := cfg.validate(); err == nil {
		t.Fatal("overlapping routes accepted")
	}
	// No manually configured source ID or bot ID; credentials themselves are not identity.
	endpoint := first.Mattermost
	before := endpoint.Source("aaaaaaaaaaaaaaaaaaaaaaaaaa")
	endpoint.TokenEnv = "ROTATED_TOKEN"
	if before != endpoint.Source("aaaaaaaaaaaaaaaaaaaaaaaaaa") || before == endpoint.Source("bbbbbbbbbbbbbbbbbbbbbbbbbb") {
		t.Fatal("identity depends on token reference or ignores bot")
	}
}

func TestAccessNoticeRolloutSettings(t *testing.T) {
	t.Setenv("WORKFLOWS_DIR", "../../workflows")
	t.Setenv("ORPHEUS_BASE_URL", "http://orpheus:8000")
	t.Setenv("MATTERMOST_ACCESS_NOTICES_FROM", "2026-11-08T00:00:00Z")
	t.Setenv("MATTERMOST_ACCESS_NOTICE_SERVICE", "Kord")
	c, err := Load()
	if err != nil || c.AccessNoticesFrom.IsZero() || c.AccessNoticeService != "Kord" {
		t.Fatal("invalid rollout settings", err)
	}
	t.Setenv("MATTERMOST_ACCESS_NOTICES_FROM", "invalid")
	if _, err = Load(); err == nil {
		t.Fatal("invalid notice cutoff accepted")
	}
	t.Setenv("MATTERMOST_ACCESS_NOTICES_FROM", "")
	t.Setenv("MATTERMOST_ACCESS_NOTICE_SERVICE", "@channel")
	if _, err = Load(); err == nil {
		t.Fatal("unsafe display label accepted")
	}
}

func TestOrdinaryUseRoutesVerifiedKindsAndPreservesSpecificOwner(t *testing.T) {
	c, err := example(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := c.Workflows[0]
	w.Access = &Access{OrdinaryAgentUse: true, ChannelOnly: true, Namespace: "test", BotID: strings.Repeat("b", 26)}
	w.Links.Enabled = new(false)
	w.SendCommentary = new(false)
	w.PrivateChannels, w.GroupMessages, w.DirectMessages, w.PublicTeamAudience = true, true, true, true
	w.Services = nil
	w.EnvFrom = nil
	c.Workflows = []Workflow{w}
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	room := strings.Repeat("r", 26)
	for _, kind := range []string{"G", "D", "P", "O"} {
		selected, err := c.Route(room, kind)
		if err != nil || selected == nil || !selected.OrdinaryUse() {
			t.Fatalf("generic route rejected %s", kind)
		}
	}
	for _, edit := range []func(*Workflow){func(w *Workflow) { w.Services = []string{"secret"} }, func(w *Workflow) { w.Memory = true }, func(w *Workflow) { w.IncludeIDs = []string{room} }, func(w *Workflow) { w.EnvFrom = []string{"TOKEN"} }, func(w *Workflow) { w.Links.Enabled = new(true) }} {
		bad := c
		bad.Workflows = slices.Clone(c.Workflows)
		edit(&bad.Workflows[0])
		if bad.validate() == nil {
			t.Fatal("privileged ordinary workflow accepted")
		}
	}
	legacy := w
	legacy.Access = nil
	legacy.ID = "existing"
	legacy.IncludeIDs = []string{room}
	legacy.DirectMessages = false
	c.Workflows = append(c.Workflows, legacy)
	selected, err := c.Route(room, "P")
	if err != nil || selected == nil || selected.ID != legacy.ID {
		t.Fatal("existing protected route was replaced")
	}
}

func TestParticipantRouting(t *testing.T) {
	c, err := example(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := c.Workflows[0]
	w.AgentID = "assistant"
	w.ParticipantRouting = true
	w.Services = []string{"kord"}
	w.Links.Enabled = new(false)
	w.StartOnMention = new(true)
	w.PrivateChannels, w.DirectMessages = true, true
	w.Access = &Access{Namespace: "mattermost:assistant", BotID: strings.Repeat("b", 26), VerifyAccountCards: true, ScopeContext: map[string]any{"agent_id": w.AgentID, "policy_space_id": "members"}, IdentityProjection: IdentityProjection{ActorField: "actor_user_id", AudienceField: "reader_user_ids"}}
	c.Workflows = []Workflow{w}
	if err = c.validate(); err != nil {
		t.Fatal(err)
	}
	originalRevision := c.Workflows[0].EffectiveRevision
	c.Workflows[0].ParticipantModels = true
	if err := c.validate(); err != nil || c.Workflows[0].EffectiveRevision != originalRevision {
		t.Fatal("model command changed the conversation revision", err)
	}
	c.Workflows[0].ParticipantModels = false
	room := strings.Repeat("r", 26)
	for _, kind := range []string{"P", "D"} {
		v, err := c.Route(room, kind)
		if err != nil || v == nil || !slices.Equal(v.IncludeIDs, []string{room}) || v.Access == nil || !v.Access.VerifyAccountCards {
			t.Fatal("unbound", kind, err)
		}
		if _, err = v.ForChat(strings.Repeat("x", 26)); err == nil {
			t.Fatal("rebound channel")
		}
	}
	if v, _ := c.Route(room, "O"); v != nil {
		t.Fatal("missing team check")
	}
	if len(c.Workflows[0].IncludeIDs) != 0 {
		t.Fatal("modified shared template")
	}
	if c.StateWorkflow(w.ID, room) == nil {
		t.Fatal("recovery lost dynamic route")
	}
	for _, edit := range []func(*Workflow){
		func(v *Workflow) { v.Access = nil },
		func(v *Workflow) { v.IncludeIDs = []string{room} },
		func(v *Workflow) { v.AgentID = "other" },
		func(v *Workflow) { v.ExcludeIDs = []string{room} },
	} {
		bad := c
		bad.Workflows = slices.Clone(c.Workflows)
		edit(&bad.Workflows[0])
		if bad.validate() == nil {
			t.Fatal("unsafe template")
		}
	}
	pinned := w
	pinned.ID = "migration"
	pinned.IncludeIDs = []string{room}
	pinned.ParticipantRouting = false
	pinned.ChatAccess = map[string]ChatAccess{room: {Deny: true}}
	c.Workflows = append(c.Workflows, pinned)
	if v, _ := c.Route(room, "P"); v != nil || c.StateWorkflow(w.ID, room) != nil {
		t.Fatal("reopened denied channel")
	}
}

func TestDisjointOrdinaryGroupRoute(t *testing.T) {
	c, err := example(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := c.Workflows[0]
	w.AgentID = "assistant"
	w.ParticipantRouting = true
	w.Services = []string{"kord"}
	w.Links.Enabled = new(false)
	w.StartOnMention = new(true)
	w.PrivateChannels, w.DirectMessages, w.PublicTeamAudience = true, true, true
	w.Access = &Access{Namespace: "mattermost:assistant", BotID: strings.Repeat("b", 26), VerifyAccountCards: true, ConnectorInput: true, LocalFiles: true, ServiceRecipient: strings.Repeat("x", 26), ScopeContext: map[string]any{"agent_id": w.AgentID, "policy_space_id": "members"}, IdentityProjection: IdentityProjection{ActorField: "actor_user_id", AudienceField: "reader_user_ids"}}
	// Both previously enabled and previously disabled public routes retain
	// private history. Other workflow policy changes still invalidate it.
	first := w
	first.PublicTeamAudience = false
	first.MaxConcurrentRuns = 1
	c.Workflows = []Workflow{first}
	if err = c.validate(); err != nil {
		t.Fatal(err)
	}
	private := c.Workflows[0]
	c.Workflows = []Workflow{w}
	if err = c.validate(); err != nil {
		t.Fatal(err)
	}
	public := c.Workflows[0]
	c.Workflows[0].GroupMessages = true
	c.Workflows[0].MaxConcurrentRuns = 10
	if err = c.validate(); err != nil {
		t.Fatal(err)
	}
	combined := c.Workflows[0]
	c.Workflows[0].AdmitFrom = combined.Since.Add(time.Hour)
	if err = c.validate(); err != nil || c.Workflows[0].EffectiveRevision != combined.EffectiveRevision ||
		!c.Workflows[0].AdmissionFrom().Equal(combined.Since.Add(time.Hour)) || !c.Workflows[0].Since.Equal(combined.Since) {
		t.Fatal("admission window reset history", err)
	}
	for _, bad := range []time.Time{combined.Since.Add(-time.Millisecond), combined.Since.Add(time.Nanosecond), combined.Since.In(time.FixedZone("x", 3600))} {
		c.Workflows[0].AdmitFrom = bad
		if c.validate() == nil {
			t.Fatal("invalid activation time", bad)
		}
	}
	c.Workflows[0].AdmitFrom = time.Time{}
	if combined.EffectiveRevision != public.EffectiveRevision || !combined.RetainsRevision(private.EffectiveRevision) || !combined.RetainsRevision(public.EffectiveRevision) || !private.RetainsRevision(combined.EffectiveRevision) || private.EffectiveRevision == public.EffectiveRevision {
		t.Fatal("delivery route reset accepted history")
	}
	c.Workflows[0].Revision += "2"
	if err = c.validate(); err != nil || c.Workflows[0].RetainsRevision(public.EffectiveRevision) || c.Workflows[0].RetainsRevision(private.EffectiveRevision) {
		t.Fatal("unrelated revision treated as same", err)
	}
	group := w
	group.ID = "ordinary"
	group.AgentID = ""
	group.Services = nil
	group.Access = &Access{Namespace: w.Access.Namespace, BotID: w.Access.BotID, ChannelOnly: true, OrdinaryAgentUse: true}
	group.PrivateChannels, group.DirectMessages, group.PublicTeamAudience, group.ParticipantRouting = false, false, false, false
	group.GroupMessages = true
	group.SendCommentary = new(false)
	c.Workflows = []Workflow{group, w}
	if err = c.validate(); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"G", "D", "P", "O"} {
		route, err := c.Route(strings.Repeat("r", 26), kind)
		if err != nil || route == nil || route.OrdinaryUse() != (kind == "G") {
			t.Fatal(kind, err)
		}
	}
	c.Workflows[0].PrivateChannels = true
	if c.validate() == nil {
		t.Fatal("overlap allowed")
	}
	c.Workflows = []Workflow{w}
	for _, id := range []string{w.Access.BotID, "bad"} {
		a := *w.Access
		a.ServiceRecipient = id
		c.Workflows[0].Access = &a
		if c.validate() == nil {
			t.Fatal("invalid service recipient")
		}
	}
}
