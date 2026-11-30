package orpheus

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

func TestCloseReportChecksExactCoreReceipt(t *testing.T) {
	const secret = "synthetic-close-receipt-not-a-real-secret"
	req := agentcontract.ReportJobClose{RequestID: uuid.New(), InvocationID: uuid.New(), JobID: uuid.New(), BindingSHA256: strings.Repeat("5", 64), Outcome: "delivered", Connector: "mattermost", Source: "synthetic", PreviousInvocationID: new(uuid.New())}
	if err := req.Seal(secret); err != nil {
		t.Fatal(err)
	}
	for _, fault := range []string{"none", "request_id", "invocation_id", "job_id", "binding_sha256", "closed", "extra", "case", "unavailable", "conflict"} {
		t.Run(fault, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var actual agentcontract.ReportJobClose
				if r.URL.Path != "/api/v1/agent-access/report-job/close" || r.Method != "POST" || r.Header.Get("Authorization") == "" || json.NewDecoder(r.Body).Decode(&actual) != nil || !reflect.DeepEqual(actual, req) || !actual.Verify(secret) {
					t.Error("invalid request")
					return
				}
				reply := map[string]any{"request_id": req.RequestID, "invocation_id": req.InvocationID, "job_id": req.JobID, "binding_sha256": req.BindingSHA256, "closed": true}
				switch fault {
				case "none":
				case "closed":
					reply[fault] = false
				case "extra":
					reply["status"] = "untrusted"
				case "case":
					delete(reply, "closed")
					reply["Closed"] = true
				case "unavailable":
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				case "conflict":
					w.WriteHeader(http.StatusConflict)
					return
				default:
					reply[fault] = uuid.NewString()
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			defer srv.Close()
			c, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: srv.URL}}, "local-test")
			if err != nil {
				t.Fatal(err)
			}
			if err = c.CloseReportJob(t.Context(), req); (err == nil) != (fault == "none") {
				t.Fatal("incorrect closure receipt", err)
			}
		})
	}
}
