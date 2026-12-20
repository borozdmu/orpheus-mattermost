package service

import (
	"slices"
	"testing"
)

func TestParticipantToolDecision(t *testing.T) {
	allowed := []string{"figma-read", "space"}
	for _, bad := range []string{
		`{"ok":true,"request_id":"stale","result":{"services":["space"]}}`,
		`{"ok":true,"request_id":"abc","result":{"services":null}}`,
		`{"ok":true,"request_id":"abc","result":{"services":["space","space"]}}`,
		`{"ok":true,"request_id":"abc","result":{"services":[],"services":["space"]}}`,
		`{"ok":true,"request_id":"abc","result":true}`,
		`{"ok":false,"request_id":"abc","result":{"services":["space"]}}`,
	} {
		if _, err := grantedTools([]byte(bad), "abc", allowed); err == nil {
			t.Fatal(bad)
		}
	}
	got, err := grantedTools([]byte(`{"ok":true,"request_id":"abc","result":{"services":["space","unknown","figma-read"]}}`), "abc", allowed)
	if err != nil || !slices.Equal(got, allowed) {
		t.Fatal(got, err)
	}
}
