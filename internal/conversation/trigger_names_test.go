package conversation

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

func namedWorkflow(t *testing.T, fields string) config.Workflow {
	t.Helper()
	dir := t.TempDir()
	file := "---\nid: assistant\nrevision: '1'\nreconcile_from: '2026-01-01T00:00:00Z'\nprofile: default\nsandbox_template: assistant\nmattermost: {base_url: 'https://chat.example.com', token_env: MM_TOKEN}\n" + fields + "\n---\n"
	if err := os.WriteFile(filepath.Join(dir, "assistant.md"), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKFLOWS_DIR", dir)
	t.Setenv("ORPHEUS_BASE_URL", "http://orpheus:8080")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Workflows[0]
}

func TestFinanceNamesAddressOnlyTheOpeningLine(t *testing.T) {
	w := namedWorkflow(t, "trigger_names: [Финн, Финя, Финни, Финсик]")
	for _, tc := range []struct {
		body string
		want bool
	}{
		{"Финн, проверь выписку", true},
		{"финя!", true},
		{"Финни: выписка", true},
		{"Финсик.", true},
		{"Финн. **посмотри**", true},
		{"финн\nдальше", true},
		{"@finance help", true},
		{"Финнский отчёт", false},
		{"Вчера Финн проверил", false},
		{"финн.example.com", false},
		{"**Финн**, проверь", false},
		{"`Финн`, проверь", false},
		{"    Финн, проверь", false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			if got := AddressesBot(tc.body, w, "finance"); got != tc.want {
				t.Fatalf("AddressesBot(%q) = %t, want %t", tc.body, got, tc.want)
			}
		})
	}
	plain := namedWorkflow(t, "")
	if AddressesBot("Финн, проверь", plain, "finance") {
		t.Fatal("a workflow without names accepted a name")
	}
	if !AddressesBot("@finance help", plain, "finance") {
		t.Fatal("username mention stopped working")
	}
}

func TestFinanceNameContinuesAPrivateThread(t *testing.T) {
	w := namedWorkflow(t, "trigger_names: [Финн]")
	b := Builder{Workflow: w, Bot: mattermost.User{ID: id(9), Username: "finance"}}
	post := mattermost.Post{UserID: id(1), Message: "Финн, проверь"}
	if !b.Trigger(post, mattermost.Channel{Type: "P"}, true, mattermost.User{}) {
		t.Fatal("name did not continue a private thread")
	}
	post.UserID = id(9)
	if b.Trigger(post, mattermost.Channel{Type: "P"}, false, mattermost.User{IsBot: true}) {
		t.Fatal("the connector bot addressed itself by name")
	}
}
