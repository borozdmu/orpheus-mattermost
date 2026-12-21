package service

import (
	"slices"
	"testing"

	api "github.com/orpheus-agents/orpheus/client"
)

func TestParticipantToolDecision(t *testing.T) {
	allowed := []string{"figma-read", "space", "unknown"}
	for _, bad := range []string{
		`{"ok":true,"request_id":"abc","result":{"services":["../not-a-service"]}}`,
		`{"ok":true,"request_id":"stale","result":{"services":["space"]}}`,
		`{"ok":true,"request_id":"abc","result":{"services":null}}`,
		`{"ok":true,"request_id":"abc","result":{"services":["space","space"]}}`,
		`{"ok":true,"request_id":"abc","result":{"services":[],"services":["space"]}}`,
		`{"ok":true,"request_id":"abc","result":true}`,
		`{"ok":false,"request_id":"abc","result":{"services":["space"]}}`,
	} {
		if _, err := grantedTools([]byte(bad), "abc"); err == nil {
			t.Fatal(bad)
		}
	}
	got, err := grantedTools([]byte(`{"ok":true,"request_id":"abc","result":{"services":["space","unknown","figma-read"]}}`), "abc")
	if err != nil || !slices.Equal(got, allowed) {
		t.Fatal(got, err)
	}
}

func TestInstalledServicesNeverGrantRights(t *testing.T) {
	catalog := []api.Service{{Code: "space"}, {Code: "figma-read"}, {Code: "kord"}, {Code: "other"}}
	grants := []string{"figma-read", "kord", "offline", "space"}
	got, missing := installedGrants(grants, catalog)
	if !missing || !slices.Equal(got, []string{"figma-read", "kord", "space"}) {
		t.Fatal(got, missing)
	}
	base := []string{"kord"}
	first := withGrantedServices(base, got)
	if !slices.Equal(first, []string{"kord", "figma-read", "space"}) || !slices.Equal(first, withGrantedServices(first, got)) {
		t.Fatal("base services duplicated")
	}
	got, missing = installedGrants(nil, catalog)
	if missing || len(got) != 0 {
		t.Fatal("catalog granted rights without Provider")
	}
}
