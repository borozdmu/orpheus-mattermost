package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
)

// All polls, including restarts, see the same simulated bot's private preferences.
func (m *fakeSource) AccessRefusals(_ context.Context, bot, thread string) (map[string]bool, error) {
	if bot != m.bot {
		return nil, errors.New("wrong bot")
	}
	out := map[string]bool{}
	for _, batch := range m.refusals[thread] {
		for _, v := range batch {
			out[v] = true
		}
	}
	return out, nil
}
func (m *fakeSource) SaveAccessRefusal(_ context.Context, bot, thread string, versions []string) error {
	if bot != m.bot {
		return errors.New("wrong bot")
	}
	if m.refusals == nil {
		m.refusals = map[string][][]string{}
	}
	for _, saved := range m.refusals[thread] {
		if slices.Equal(saved, versions) {
			return nil
		}
	}
	m.refusals[thread] = append(m.refusals[thread], slices.Clone(versions))
	return nil
}

func privateEvents(t *testing.T, log *traceCapture) int {
	t.Helper()
	n := 0
	for line := range strings.Lines(log.String()) {
		var event map[string]string
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event["msg"] != "access_refusal" {
			if event["reason"] == "service_access_denied" || event["reason"] == "input_subject_denied" || event["reason"] == "access_notice" {
				t.Fatal("public or identified denial")
			}
			continue
		}
		n++
		if event["transport"] != "mattermost" || event["status"] != "403" || len(event["receipt"]) != 32 || len(event) != 6 {
			t.Fatal("unexpected refusal event fields")
		}
	}
	return n
}

func TestPrivateGroupRefusal(t *testing.T) {
	for _, code := range []string{"service_access_denied", "input_subject_denied"} {
		t.Run(code, func(t *testing.T) {
			e, core, mm, _, key, w := protectedFixture(t)
			log := captureTrace(t, e)
			root := mm.posts[0]
			core.failure = &orpheus.Error{Status: 403, Code: code}
			step := func() {
				t.Helper()
				if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
					t.Fatal(err)
				}
			}
			step()
			if mm.calls != 0 || len(mm.posts) != 1 {
				t.Fatalf("public denial posts=%d", mm.calls)
			}
			restart := func() {
				e = &Engine{Config: e.Config, MM: mm, API: core, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID, logger: e.logger}
			}
			restart()
			for range 3 {
				step()
			}
			if len(core.attempts) != 1 || len(core.submitted) != 0 || privateEvents(t, log) != 1 || len(mm.refusals[key.External()]) != 1 {
				t.Fatal("denial repeated or not recorded")
			}
			next := strings.Repeat("j", 26)
			appendAccessPost(mm, key, next, root.UserID, "@orpheus independent", 13000)
			step()
			if len(core.attempts) != 2 || len(core.submitted) != 1 || !slices.Equal(core.submitted[0].Envelope.TriggerIDs, []string{next}) || strings.Contains(joinedInput(core.submitted[0].Messages), "ORIGINAL_REQUEST_BODY") {
				t.Fatal("independent input blocked or contaminated")
			}
			restart()
			step()
			if len(core.attempts) != 2 || mm.calls != 0 || privateEvents(t, log) != 1 {
				t.Fatal("replayed after acceptance")
			}
		})
	}
}

func TestTemporaryGroupFailureIsNotRefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{"unavailable", 503, "service_access_denied"}, {"expired", 401, "input_subject_denied"}, {"unknown", 403, "unknown_failure"}, {"temporarily_busy", 429, "service_access_denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, core, mm, _, key, w := protectedFixture(t)
			log := captureTrace(t, e)
			core.failure = &orpheus.Error{Status: tc.status, Code: tc.code}
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil || mm.calls != 0 || len(mm.refusals) > 0 || privateEvents(t, log) != 0 {
				t.Fatal("transient error made final")
			}
			for range 2 {
				if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
					t.Fatal(err)
				}
			}
			if len(core.submitted) != 1 || len(core.attempts) != 2 || mm.calls != 0 || privateEvents(t, log) != 0 {
				t.Fatal("recovery failed")
			}
		})
	}
}

func TestGroupRefusalLostAcceptance(t *testing.T) {
	e, core, mm, _, key, w := protectedFixture(t)
	core.lost = true
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil {
		t.Fatal("expected lost response")
	}
	core.failure = &orpheus.Error{Status: http.StatusForbidden, Code: "service_access_denied"}
	e = &Engine{Config: e.Config, MM: mm, API: core, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID}
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.attempts) != 1 || len(core.submitted) != 1 || mm.calls != 0 || len(mm.refusals) != 0 {
		t.Fatal("accepted input was retried", err)
	}
}

type uncertainRefusalStore struct {
	*accessSource
	failBefore, lost bool
	writes           int
}

func (m *uncertainRefusalStore) SaveAccessRefusal(ctx context.Context, bot, thread string, versions []string) error {
	m.writes++
	if m.failBefore {
		m.failBefore = false
		return errors.New("simulated failed write")
	}
	if err := m.fakeSource.SaveAccessRefusal(ctx, bot, thread, versions); err != nil {
		return err
	}
	if m.lost {
		m.lost = false
		return errors.New("simulated lost reply")
	}
	return nil
}

func TestGroupRefusalWriteRecovery(t *testing.T) {
	for _, lost := range []bool{false, true} {
		e, core, mm, _, key, w := protectedFixture(t)
		src := &uncertainRefusalStore{accessSource: mm, failBefore: !lost, lost: lost}
		e.MM = src
		log := captureTrace(t, e)
		core.failure = &orpheus.Error{Status: 403, Code: "service_access_denied"}
		first := e.Thread(t.Context(), w, key, mm.channel, true)
		if (first == nil) != lost {
			t.Fatal("unconfirmed write reported complete", first)
		}
		if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
			t.Fatal(err)
		}
		e = &Engine{Config: e.Config, MM: src, API: core, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID, logger: e.logger}
		if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.attempts) != 1 || len(core.submitted) != 0 || mm.calls != 0 || privateEvents(t, log) != 1 || len(mm.refusals[key.External()]) != 1 || lost && src.writes != 1 {
			t.Fatal("receipt recovery replayed or lost input", err)
		}
	}
}
func TestGroupRefusalBindsEachVersion(t *testing.T) {
	e, core, mm, _, key, w := protectedFixture(t)
	log := captureTrace(t, e)
	original := mm.posts[0]
	second := strings.Repeat("j", 26)
	appendAccessPost(mm, key, second, original.UserID, "@orpheus second", original.CreateAt)
	core.failure = &orpheus.Error{Status: 403, Code: "input_subject_denied"}
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.attempts) != 1 || len(core.attempts[0].Envelope.TriggerIDs) != 2 || mm.calls != 0 || privateEvents(t, log) != 1 {
		t.Fatal("batch not recorded exactly once", err)
	}
	mm.posts[1].Message = "@orpheus edited"
	mm.posts[1].EditAt = 3030
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.submitted) != 1 || !slices.Equal(core.submitted[0].Envelope.TriggerIDs, []string{second}) {
		t.Fatal("edited version not independent", err)
	}
}

// Exercise the real Mattermost preference client without opening a socket.
// Only its REST transport is simulated. A fresh client reads the same state.
type preferenceSource struct {
	*accessSource
	client *mattermost.Client
}

func (s preferenceSource) AccessRefusals(ctx context.Context, bot, thread string) (map[string]bool, error) {
	return s.client.AccessRefusals(ctx, bot, thread)
}
func (s preferenceSource) SaveAccessRefusal(ctx context.Context, bot, thread string, v []string) error {
	return s.client.SaveAccessRefusal(ctx, bot, thread, v)
}

func TestGroupRefusalPrivateREST(t *testing.T) {
	for _, mode := range []string{"normal", "lost_write_reply", "ignored_write", "read_failure", "wrong_owner"} {
		t.Run(mode, func(t *testing.T) {
			e, core, mm, _, key, w := protectedFixture(t)
			log := captureTrace(t, e)
			root := mm.posts[0]
			var prefs []map[string]string
			writes := 0
			failing := true
			connect := func() {
				c := mattermost.New("https://synthetic.invalid", "synthetic", time.Second)
				c.HTTP.Transport = localRoundTrip(func(r *http.Request) (*http.Response, error) {
					base := "/api/v4/users/" + mm.bot + "/preferences"
					body, status := "{}", 200
					switch {
					case r.Method == "PUT" && r.URL.Path == base:
						defer func() {
							if err := r.Body.Close(); err != nil {
								t.Error(err)
							}
						}()
						var row []map[string]string
						if err := json.NewDecoder(r.Body).Decode(&row); err != nil || len(row) != 1 {
							t.Fatal("preference request", err)
						}
						p := row[0]
						if len(p) != 4 || p["user_id"] != mm.bot || !strings.HasPrefix(p["category"], "deny_") || len(p["category"]) != 32 || len(p["name"]) != 32 {
							t.Fatal("wrong bot or key")
						}
						data, _ := json.Marshal(p)
						for _, secret := range []string{root.ID, root.UserID, root.ChannelID, root.Message, key.Workflow, "@orpheus", "service_access_denied"} {
							if strings.Contains(string(data), secret) {
								t.Fatal("raw identifier or content in preference")
							}
						}
						writes++
						if !failing || mode != "ignored_write" {
							prefs = row
						}
						if failing && mode == "lost_write_reply" {
							return nil, errors.New("write reply lost")
						}
					case r.Method == "GET" && strings.HasPrefix(r.URL.Path, base+"/deny_"):
						switch {
						case failing && mode == "read_failure":
							status = 503
						case len(prefs) == 0:
							status = 404
						default:
							if r.URL.Path != base+"/"+prefs[0]["category"] {
								t.Fatal("wrong receipt category")
							}
							encoded, _ := json.Marshal(prefs)
							body = string(encoded)
							if failing && mode == "wrong_owner" {
								body = strings.ReplaceAll(body, mm.bot, strings.Repeat("x", 26))
							}
						}
					default:
						t.Fatal("unexpected API operation")
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				e = &Engine{Config: e.Config, MM: preferenceSource{mm, c}, API: core, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID, logger: e.logger}
			}
			connect()
			core.failure = &orpheus.Error{Status: 403, Code: "service_access_denied"}
			err := e.Thread(t.Context(), w, key, mm.channel, true)
			blocked := mode == "read_failure" || mode == "ignored_write" || mode == "wrong_owner"
			if (err != nil) != blocked || blocked && privateEvents(t, log) != 0 || mode == "read_failure" && len(core.attempts) > 0 {
				t.Fatal("did not distinguish confirmed and unconfirmed receipts", mode, err)
			}
			failing = false
			if err = e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
				t.Fatal(err)
			}
			connect()
			if err = e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(prefs) != 1 || len(core.attempts) != 1 || len(core.submitted) != 0 || mm.calls != 0 || privateEvents(t, log) != 1 || mode == "lost_write_reply" && writes != 1 {
				t.Fatal("replayed after client restart", err)
			}
			id := strings.Repeat("f", 26)
			appendAccessPost(mm, key, id, root.UserID, "@orpheus independent", 11000)
			if err = e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.submitted) != 1 || !slices.Equal(core.submitted[0].Envelope.TriggerIDs, []string{id}) {
				t.Fatal("blocked independent post", err)
			}
		})
	}
}
