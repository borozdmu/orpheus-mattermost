package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

func TestLocalParticipantChannel(t *testing.T) {
	for _, tc := range []struct {
		name, field     string
		denied, reached bool
	}{
		{"local null", `,"shared":null`, false, true},
		{"local false", `,"shared":false`, false, true},
		{"remote", `,"shared":true`, false, false},
		{"absent", "", false, false},
		{"directory refusal", `,"shared":null`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _, mm, _, key, w := protectedFixture(t)
			w.ParticipantRouting = true
			w.PrivateChannels = true
			w.AgentID = "finance"
			w.Access.VerifyAccountCards = true
			w.Access.ScopeContext = map[string]any{"agent_id": "finance", "policy_space_id": "finance-test"}
			w.Access.IdentityProjection.Subjects = nil
			t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
			for _, letter := range "cdefgijk" {
				mm.audience = append(mm.audience, strings.Repeat(string(letter), 26))
			}
			slices.Sort(mm.audience)
			mm.channel = mattermost.Channel{}
			if err := json.Unmarshal([]byte(`{"id":"`+key.Channel+`","type":"P","delete_at":0`+tc.field+`}`), &mm.channel); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     string `json:"request_id"`
					Method string `json:"method"`
					Params struct {
						IDs      []string       `json:"external_ids"`
						Accounts map[string]int `json:"accounts"`
					} `json:"params"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil {
					t.Error("bad request")
					return
				}
				calls.Add(1)
				var result any
				switch req.Method {
				case "external.resolve_audience_accounts":
					accounts := map[string]int{}
					for i, id := range req.Params.IDs {
						accounts[id] = i + 1
					}
					if len(accounts) != 9 || accounts[e.Bot.ID] != 0 {
						t.Error("wrong audience", len(accounts))
					}
					result = accounts
				case "external.confirm_audience":
					if len(req.Params.Accounts) != 9 {
						t.Error("incomplete confirmation")
					}
					result = !tc.denied
				default:
					t.Error(req.Method)
				}
				_ = json.NewEncoder(rw).Encode(map[string]any{"ok": true, "request_id": req.ID, "result": result})
			}))
			old := accountDirectoryHTTP
			accountDirectoryHTTP = srv.Client()
			t.Cleanup(func() { accountDirectoryHTTP = old; srv.Close() })
			t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", srv.URL)
			t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_TOKEN", strings.Repeat("x", 32))
			ids, _, err := e.confirmAudience(t.Context(), w, key)
			if (err == nil) != (tc.reached && !tc.denied) || tc.reached && calls.Load() != 2 || !tc.reached && calls.Load() != 0 || err == nil && !slices.Equal(ids, mm.audience) {
				t.Fatalf("calls=%d members=%d err=%v", calls.Load(), len(ids), err)
			}
		})
	}
}
