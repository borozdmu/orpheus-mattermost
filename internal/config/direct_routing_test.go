package config

import (
	"slices"
	"strings"
	"testing"
)

func TestSignedDirectMessageOwnership(t *testing.T) {
	base, err := example(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	private := strings.Repeat("d", 26)
	other := strings.Repeat("e", 26)
	ordinary := base.Workflows[0]
	ordinary.ID = "ordinary"
	ordinary.DirectMessages, ordinary.PrivateChannels = true, true
	ordinary.SendCommentary, ordinary.Links.Enabled = new(false), new(false)
	ordinary.Access = &Access{OrdinaryAgentUse: true, ChannelOnly: true, Namespace: "test", BotID: strings.Repeat("b", 26)}
	signed := func(id, chat string) Workflow {
		w := base.Workflows[0]
		w.ID, w.AgentID = id, "assistant"
		w.DirectMessages, w.PrivateChannels = true, true
		w.Links.Enabled = new(false)
		w.IncludeIDs = []string{chat}
		w.Services = []string{"kord"}
		w.Access = accessFixture()
		w.Access.VerifyAccountCards = true
		w.Access.ScopeContext["agent_id"] = w.AgentID
		return w
	}
	first := signed("first", private)
	second := signed("second", other)
	denied := strings.Repeat("x", 26)
	second.IncludeIDs = append(second.IncludeIDs, denied)
	second.ChatAccess = map[string]ChatAccess{other: {Access: second.Access}, denied: {Deny: true}}
	second.Access = nil
	for _, order := range [][]Workflow{{ordinary, first, second}, {second, first, ordinary}} {
		cfg := base
		cfg.Workflows = slices.Clone(order)
		if err := cfg.validate(); err != nil {
			t.Fatal(err)
		}
		for chat, want := range map[string]string{private: "first", other: "second", strings.Repeat("y", 26): "ordinary", denied: ""} {
			w, err := cfg.Route(chat, "D")
			if err != nil || want == "" && w != nil || want != "" && (w == nil || w.ID != want) {
				t.Fatalf("route for %s: got %v, %v; want %q", chat, w, err, want)
			}
		}
	}
	for name, edit := range map[string]func(*Workflow){
		"legacy ignores explicit IDs": func(w *Workflow) { w.AgentID = ""; w.Access = nil },
		"missing corporate access":    func(w *Workflow) { w.Access = nil },
		"unsigned audience":           func(w *Workflow) { w.Access.VerifyAccountCards = false },
		"different corporate agent":   func(w *Workflow) { w.Access.ScopeContext["agent_id"] = "different" },
		"unguarded registry entry": func(w *Workflow) {
			w.Access.VerifyAccountCards = false
			w.ChatAccess = map[string]ChatAccess{other: {Access: w.Access}}
			w.Access = nil
		},
		"same signed DM":           func(w *Workflow) { w.IncludeIDs = []string{private} },
		"second ordinary fallback": func(w *Workflow) { *w = ordinary; w.ID = "another" },
	} {
		t.Run(name, func(t *testing.T) {
			w := signed("test", other)
			edit(&w)
			cfg := base
			cfg.Workflows = []Workflow{ordinary, first, w}
			if err := cfg.validate(); err == nil {
				t.Fatal("ambiguous or unconfirmed direct message ownership accepted")
			}
		})
	}
}
