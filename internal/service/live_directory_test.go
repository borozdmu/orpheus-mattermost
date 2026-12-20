package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
)

func TestLiveDirectoryProjectsCurrentMembers(t *testing.T) {
	t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
	first, entrant, bot := strings.Repeat("a", 26), strings.Repeat("c", 26), strings.Repeat("b", 26)
	binding := config.Access{Namespace: "mattermost:test", BotID: bot, ScopeContext: map[string]any{"agent_id": "finance"}, VerifyAccountCards: true, IdentityProjection: config.IdentityProjection{ActorField: "requester", AudienceField: "readers", Subjects: map[string]config.SubjectID{first: config.SubjectID("42")}}}
	accounts := map[string]int{first: 42, entrant: 55}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     string `json:"request_id"`
			Method string `json:"method"`
			Params struct {
				Provider string   `json:"provider"`
				AgentKey string   `json:"agent_key"`
				IDs      []string `json:"external_ids"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "external.resolve_audience_accounts" || req.Params.Provider != "mattermost" || req.Params.AgentKey != "finance" || len(req.Params.IDs) != 2 {
			t.Error("unexpected directory request", err)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "request_id": req.ID, "result": accounts})
	}))
	defer srv.Close()
	orig := accountDirectoryHTTP
	accountDirectoryHTTP = srv.Client()
	t.Cleanup(func() { accountDirectoryHTTP = orig })
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", srv.URL)
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_TOKEN", strings.Repeat("k", 32))
	roster := []string{first, bot, entrant}
	certified, err := resolveLiveHumans(t.Context(), binding, roster)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := certified.Digest()
	if err != nil || !matchesPriorProjection(certified, roster, prior) {
		t.Fatal("matching historical mapping lost", err)
	}
	certified.IdentityProjection.Subjects[entrant] = config.SubjectID("88")
	if matchesPriorProjection(certified, roster, prior) {
		t.Fatal("changed user inherited file access")
	}
	projected, _, err := projectAccess(binding, roster, entrant)
	if err != nil || string(projected["readers"]) != "[42,55]" {
		t.Fatal(projected, err)
	}
	if len(binding.IdentityProjection.Subjects) != 1 {
		t.Fatal("configured subjects changed")
	}
	projected, _, err = projectAccess(binding, []string{bot, first}, first)
	if err != nil || string(projected["readers"]) != "[42]" {
		t.Fatal(projected, err)
	}
	accounts[first] = 41
	if _, _, err = projectAccess(binding, roster, entrant); err == nil {
		t.Fatal("accepted changed account binding")
	}
	delete(accounts, entrant)
	if _, _, err = projectAccess(binding, roster, entrant); err == nil {
		t.Fatal("accepted incomplete audience")
	}
}

func TestParticipantRoutingResolvesEveryReader(t *testing.T) {
	t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
	a, b, bot := strings.Repeat("a", 26), strings.Repeat("b", 26), strings.Repeat("z", 26)
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_TOKEN", strings.Repeat("k", 32))
	var deny atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     string `json:"request_id"`
			Params struct {
				IDs []string `json:"external_ids"`
			} `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || strings.Join(req.Params.IDs, ",") != a+","+b {
			t.Error("wrong audience")
			return
		}
		ids := map[string]int{a: 41, b: 42}
		if deny.Load() {
			delete(ids, b)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"request_id": req.ID, "ok": true, "result": ids})
	}))
	defer srv.Close()
	prev := accountDirectoryHTTP
	accountDirectoryHTTP = srv.Client()
	t.Cleanup(func() { accountDirectoryHTTP = prev })
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", srv.URL)
	binding := config.Access{Namespace: "mattermost:test", BotID: bot, VerifyAccountCards: true, ScopeContext: map[string]any{"agent_id": "assistant", "policy_space_id": "members"}, IdentityProjection: config.IdentityProjection{ActorField: "actor_user_id", AudienceField: "reader_user_ids"}}
	for _, actor := range []string{a, b} {
		scope, _, err := projectAccess(binding, []string{a, b, bot}, actor)
		if err != nil || string(scope["reader_user_ids"]) != "[41,42]" {
			t.Fatal(scope, err)
		}
	}
	deny.Store(true)
	if _, _, err := projectAccess(binding, []string{a, b, bot}, a); err == nil {
		t.Fatal("missing reader granted access")
	}
}
