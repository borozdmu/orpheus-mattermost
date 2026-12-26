package orpheus

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

func TestDecisionWire(t *testing.T) {
	key := strings.Repeat("x", 40)
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", key)
	q := agentcontract.PendingDecision{ID: uuid.New(), Action: "Создать файл отчёта"}
	for _, mode := range []string{"list", "accept", "decline", "duplicate", "wrong-request", "wrong-invocation", "missing-list", "trailing", "redirect", "lost", "forbidden", "bad-reply"} {
		t.Run(mode, func(t *testing.T) {
			req := agentcontract.DecisionRequest{RequestID: uuid.New(), InvocationID: uuid.New(), AssignmentDigest: strings.Repeat("a", 64),
				Actor: agentcontract.Principal{ID: "actor", Namespace: "mm", PrincipalID: "42"},
				Route: agentcontract.Route{Connector: "mattermost", Source: "source", Chat: "room", Thread: "thread", Message: "message"}}
			path := "/api/v1/agent-access/requests"
			if mode != "list" && mode != "duplicate" {
				req.QuestionID, req.Decision = q.ID, "accept"
				if mode == "decline" {
					req.Decision = "decline"
				}
				path += "/reply"
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var got agentcontract.DecisionRequest
				if calls.Add(1) != 1 || r.Method != "POST" || r.URL.Path != path || r.Header.Get("Authorization") != "Bearer synthetic" ||
					r.Header.Get("Idempotency-Key") != "" || json.NewDecoder(r.Body).Decode(&got) != nil || !got.Verify(key) {
					t.Error("invalid delivery")
					w.WriteHeader(403)
					return
				}
				got.Signature = ""
				if got != req {
					t.Error("changed decision")
				}
				answer := agentcontract.DecisionResponse{RequestID: req.RequestID, InvocationID: req.InvocationID, Requests: []agentcontract.PendingDecision{}}
				switch mode {
				case "list", "bad-reply":
					answer.Requests = append(answer.Requests, q)
				case "duplicate":
					answer.Requests = []agentcontract.PendingDecision{q, q}
				case "wrong-request":
					answer.RequestID = uuid.New()
				case "wrong-invocation":
					answer.InvocationID = uuid.New()
				case "missing-list":
					answer.Requests = nil
				case "redirect":
					http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
					return
				case "lost":
					panic(http.ErrAbortHandler)
				case "forbidden":
					w.WriteHeader(403)
					return
				}
				_ = json.NewEncoder(w).Encode(answer)
				if mode == "trailing" {
					_, _ = w.Write([]byte("{}"))
				}
			}))
			defer server.Close()
			c, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: server.URL}}, "synthetic")
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.Decision(t.Context(), req)
			if calls.Load() != 1 || (err == nil) != (mode == "list" || mode == "accept" || mode == "decline") || mode == "list" && (len(got) != 1 || got[0] != q) {
				t.Fatalf("calls=%d, error=%v", calls.Load(), err)
			}
		})
	}
}
