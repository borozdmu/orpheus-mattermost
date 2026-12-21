package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

func migratedReport(t *testing.T, f reportTest, account int) config.Workflow {
	t.Helper()
	w := f.w
	a := *w.Access
	a.IdentityProjection.Subjects = nil
	w.Access = &a
	w.ParticipantRouting = true
	w.HistoryNamespaces = []string{w.ID}
	w.EffectiveRevision = "after-migration"
	w.Since = time.Now().Add(time.Second)
	t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
	directory := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     string `json:"request_id"`
			Method string `json:"method"`
			Params struct {
				IDs []string `json:"external_ids"`
			} `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Method != "external.resolve_audience_accounts" || len(req.Params.IDs) == 0 {
			t.Error("wrong recipient query")
			rw.WriteHeader(403)
			return
		}
		result := map[string]int{}
		for _, id := range req.Params.IDs {
			uid, err := strconv.Atoi(string(f.w.Access.IdentityProjection.Subjects[id]))
			if err != nil {
				t.Error("foreign reader")
				rw.WriteHeader(403)
				return
			}
			result[id] = uid
		}
		if _, ok := result[f.card.Actor]; ok {
			result[f.card.Actor] = account
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"ok": true, "request_id": req.ID, "result": result})
	}))
	old := accountDirectoryHTTP
	accountDirectoryHTTP = directory.Client()
	t.Cleanup(func() { accountDirectoryHTTP = old; directory.Close() })
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", directory.URL)
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_TOKEN", strings.Repeat("x", 32))
	return w
}

func TestDeliveredReportAfterParticipantMigration(t *testing.T) {
	for _, test := range []string{"restart", "different account", "wrong history", "after cutover", "changed policy", "unacknowledged", "reassigned with matching digest", "invalid signature", "different run"} {
		t.Run(test, func(t *testing.T) {
			count := 1
			if test == "restart" || test == "unacknowledged" {
				count = 4
			}
			f := reportFixture(t, count)
			if count == 4 {
				checkpoint := methodCheckpoint(t, f, 1, 17)
				publishMethodResult(t, f, reportjob.CheckpointName, checkpoint)
				methodThread(t, f)
			}
			publishMethodResult(t, f, reportjob.WorkbookName, methodWorkbook(t))
			methodThread(t, f)
			if len(f.api.closures) != 1 || f.api.closures[0].Outcome != "delivered" {
				t.Fatal("missing delivery closure")
			}
			original := f.api.closures[0]
			f.e.closedReport = uuid.Nil
			uploads, posts, attempts := f.mm.uploads, len(f.mm.posts), len(f.api.attempts)
			account := 42
			if test == "different account" || test == "reassigned with matching digest" {
				account = 43
			}
			w := migratedReport(t, f, account)
			switch test {
			case "reassigned with matching digest", "invalid signature":
				session := &f.api.snapshot.Sessions[0]
				env, err := contract(*session, session.Runs[0])
				if err != nil {
					t.Fatal(err)
				}
				if test == "invalid signature" {
					t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("b", 32))
				} else {
					copy := *w.Access
					copy.IdentityProjection.Subjects = map[string]config.SubjectID{f.card.Actor: config.SubjectID("43")}
					env.AccessProof.ProjectionDigest, err = copy.Digest()
					if err != nil {
						t.Fatal(err)
					}
					session.Messages[0].Metadata = testMetadata(env)
				}
			case "different run":
				s := &f.api.snapshot.Sessions[0]
				s.Runs[0].ID = uuid.NewString()
				s.Messages[0].RunID = s.Runs[0].ID
			case "wrong history":
				w.HistoryNamespaces = []string{"other"}
			case "after cutover":
				w.Since = time.UnixMilli(1)
			case "changed policy":
				w.Access.ScopeContext = map[string]any{"agent_id": "mark", "policy_space_id": "another"}
			case "unacknowledged":
				f.api.closeError = errors.New("lost acknowledgement")
			}
			err := f.e.Thread(t.Context(), w, f.key, f.mm.channel, true)
			if test == "restart" || test == "unacknowledged" {
				if !errors.Is(err, f.api.closeError) {
					t.Fatalf("close result: %v", err)
				}
				if len(f.api.closures) != 2 || f.api.closures[1].RequestID != original.RequestID {
					t.Fatal("changed closure")
				}
				f.api.closeError = nil
				f.w = w
				methodThread(t, f)
				want := 2
				if test == "unacknowledged" {
					want++
				}
				if len(f.api.closures) != want || f.api.closures[want-1].RequestID != original.RequestID {
					t.Fatal("wrong close retry")
				}
			} else if err == nil || len(f.api.closures) != 1 {
				t.Fatal("accepted mismatched history")
			}
			if f.mm.uploads != uploads || len(f.mm.posts) != posts || len(f.api.attempts) != attempts || len(w.Access.IdentityProjection.Subjects) != 0 {
				t.Fatal("replayed report or mutated live route")
			}
		})
	}
}
