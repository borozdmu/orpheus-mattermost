package config

import "testing"

func TestHistoryOwnership(t *testing.T) {
	w := Workflow{ID: "current", AgentID: "assistant", ParticipantRouting: true, HistoryNamespaces: []string{"old"}}
	if ValidateStateRefs([]Workflow{w}) != nil {
		t.Fatal("valid history rejected")
	}
	for _, other := range []Workflow{{ID: "old"}, {ID: "second", ParticipantRouting: true, HistoryNamespaces: []string{"old"}}} {
		if ValidateStateRefs([]Workflow{w, other}) == nil {
			t.Fatal("shared history")
		}
	}
	changed := w
	changed.HistoryNamespaces = nil
	if SameStateRefs([]Workflow{w}, []Workflow{changed}) {
		t.Fatal("history moved at reload")
	}
	w.ParticipantRouting = false
	if ValidateStateRefs([]Workflow{w}) == nil {
		t.Fatal("legacy binding gained history")
	}
}
