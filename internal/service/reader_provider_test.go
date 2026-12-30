package service

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus/agentcontract"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
)

// No socket and no directory keys. Independently parse the route as maps,
// like the Provider. A tool decision or a bare boolean must not authorize it.
func installRouteDirectory(t *testing.T, c *readerCore) {
	t.Helper()
	accountDirectoryHTTP = &http.Client{Transport: localRoundTrip(func(r *http.Request) (*http.Response, error) {
		defer func() { _ = r.Body.Close() }()
		var request struct {
			ID     string         `json:"request_id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		if err := dec.Decode(&request); err != nil {
			return nil, err
		}
		var result any = true
		if request.Params["tool_recipients"] != nil {
			result = map[string]any{"services": []string{}}
		}
		if reply, ok := request.Params["reply"].(map[string]any); ok {
			if request.Method != "external.confirm_audience" || len(request.Params) != 4 {
				t.Fatal("unexpected method")
			}
			task := reply["assignment"].(map[string]any)
			raw, _ := json.Marshal(request.Params)
			if len(task) != 10 || strings.Contains(string(raw), "\"text\"") || strings.Contains(string(raw), "receipt") || strings.Contains(string(raw), "PRIOR_CONTEXT_PRIVATE") || strings.Contains(string(raw), c.answer) {
				t.Fatal("unsafe directory request")
			}
			c.probes = append(c.probes, string(raw))
			service := []string{}
			if c.mode == "author_dm" {
				service = []string{"kord"}
			}
			route := map[string]any{"purpose": "counsel_reply_route", "mode": c.mode, "services": service, "route_sha256": attachments.ObjectHash(task), "observation_sha256": attachments.ObjectHash(request.Params)}
			if c.breakProof || c.denied {
				route["observation_sha256"] = strings.Repeat("0", 64)
			}
			result = route
		}
		body, _ := json.Marshal(map[string]any{"request_id": request.ID, "ok": true, "result": result})
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}
}

func TestReaderCoreWitness(t *testing.T) {
	for _, minute := range []int{48, 53} {
		t.Run(fmt.Sprint(minute), func(t *testing.T) {
			e, c, m, k, w := replyFixture(t, minute)
			if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil {
				t.Fatal(err)
			}
			_, a, err := readerInput(k, c.snapshot.Sessions[0])
			if err != nil {
				t.Fatal(err)
			}
			var status int
			handler := audienceConfirmationHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), e.confirmExternal, nil)
			cl := &http.Client{Transport: localRoundTrip(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				status = rec.Code
				return rec.Result(), nil
			})}
			key := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
			check := func(s string, want bool) {
				t.Helper()
				got, err := agentcontract.Confirm(t.Context(), cl, "https://receiver.invalid/internal/audience/confirm", s, a)
				if want != (err == nil) || want && (status != http.StatusOK || got.Digest != a.Confirmation.Digest || got.InvocationID != a.InvocationID.String()) {
					t.Fatalf("witness expected=%t status=%d err=%v", want, status, err)
				}
			}
			check(key, true)
			check(strings.Repeat("x", 32), false)
			c.denied = true
			check(key, false)
			c.denied = false
			if minute == 53 {
				m.members[1] = strings.Repeat("r", 26)
			} else {
				m.posts[1].Message += " changed"
			}
			check(key, false)
			if len(c.attempts) != 1 || m.calls != 0 {
				t.Fatal("witness invoked work or delivery")
			}
		})
	}
}

func TestReaderIndependentScope(t *testing.T) {
	for _, kind := range []string{"unknown_scope", "public_elsewhere", "private_group", "untrusted_signer", "edited_question", "substitution", "deleted", "ambiguous", "expired", "missing", "signed_old_revision"} {
		t.Run(kind, func(t *testing.T) {
			e, c, m, k, w := replyFixture(t, 48)
			switch kind {
			case "unknown_scope":
				c.sign("mixed", k.Channel)
			case "public_elsewhere":
				c.sign("question_only", m.dm.ID)
			case "private_group":
				c.sign("author_sources", k.Channel)
			case "untrusted_signer":
				e.Replies.reviewer = make([]byte, 32)
			case "edited_question":
				m.posts[1].Message += " inside"
			case "substitution":
				m.posts[1].ID = strings.Repeat("v", 26)
			case "deleted":
				m.posts[1].DeleteAt = 1
			case "ambiguous":
				if err := os.WriteFile(c.path, []byte(`{"scope":"question_only","scope":"author_sources"}`), 0600); err != nil {
					t.Fatal(err)
				}
			case "expired":
				raw, err := os.ReadFile(c.path)
				if err != nil {
					t.Fatal(err)
				}
				var s routeSeal
				if json.Unmarshal(raw, &s) != nil {
					t.Fatal("missing seal")
				}
				s.Until = s.Issued
				raw, _ = json.Marshal(s)
				if err = os.WriteFile(c.path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err := os.Rename(c.path, c.path+".revoked"); err != nil {
					t.Fatal(err)
				}
			case "signed_old_revision":
				w.EffectiveRevision += "change"
			}
			_ = e.Thread(t.Context(), w, k, m.channel, true)
			if len(c.attempts) > 0 || m.calls != 0 {
				t.Fatal("used unconfirmed route")
			}
		})
	}
}
