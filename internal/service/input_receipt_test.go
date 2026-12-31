package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	api "github.com/orpheus-agents/orpheus/client"
)

// Only the real released file and the two public transition events are
// observed by the simulated installer. It never writes an input fingerprint.
func start1046(t *testing.T, b *bench1046, dir string, first bool) {
	t.Helper()
	b.e.Config.WorkflowsDir = dir
	m := Manager{Config: b.e.Config, connections: map[config.Endpoint]connection{{}: {runtime: &Runtime{Engine: b.e}}}}
	if !first {
		if err := m.startup(t.Context()); err != nil {
			t.Fatal("cold startup refused")
		}
		return
	}
	rd, wr := io.Pipe()
	defer func() {
		if err := rd.Close(); err != nil {
			t.Error(err)
		}
	}()
	m.Logger = slog.New(slog.NewJSONHandler(wr, nil))
	q := request{Phase: "armed", Operation: sum([]byte("fiction"))}
	saveStartup(t, dir, q)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { err := m.startup(ctx); _ = wr.Close(); done <- err }()
	lines := bufio.NewReader(rd)
	for _, stage := range []string{"ready", "matched"} {
		line, err := lines.ReadBytes('\n')
		var event map[string]any
		if err != nil || json.Unmarshal(line, &event) != nil || event["result"] != stage || event["operation"] != q.Operation {
			t.Fatal("closed stage")
		}
		for k := range event {
			if !slices.Contains([]string{"time", "msg", "level", "boot", "result", "operation"}, k) {
				t.Fatal("unexpected startup evidence")
			}
		}
		if stage == "ready" {
			q.Nonce = event["boot"].(string)
			q.Phase = "check"
			q.Posts = b.q.Posts
			saveStartup(t, dir, q)
		}
	}
	q.Phase = "released"
	q.Posts = nil
	saveStartup(t, dir, q)
	if err := <-done; err != nil {
		t.Fatal("release refused")
	}
	if len(b.c.attempts) != 0 || b.m.calls != 0 || b.m.downloads != 0 || b.roster.checks != 0 {
		t.Fatal("work before first admission")
	}
}

// No stores on the receiver disk. These are the synthetic remote systems.
// An independent process receives only the ordinary release marker and these.
type row1046 map[string]string
type outside1046 struct {
	Posts       []mattermost.Post
	History     conversation.Snapshot
	Preferences map[string][]row1046
	Calls       int
}
type mock1046 struct {
	*source1046
	inputReceipts
	prefs         map[string][]row1046
	reads, writes int
	fault         string
}

func (m *mock1046) AccessRefusals(ctx context.Context, bot, thread string) (map[string]bool, error) {
	if m.fault == "offline" {
		return nil, &mattermost.HTTPError{Status: http.StatusServiceUnavailable}
	}
	return m.source1046.AccessRefusals(ctx, bot, thread)
}
func (m *mock1046) Upload(context.Context, string, string, io.Reader) (mattermost.FileInfo, error) {
	panic("unexpected upload")
}
func (m *mock1046) Download(ctx context.Context, id string, n int64) ([]byte, error) {
	b, err := m.source1046.Download(ctx, id, n)
	if m.fault == "second_projection" && id[0] == 'g' {
		m.mode = "file_io"
	}
	if m.fault == "bytes" && id[0] == 'f' {
		return []byte("zzz"), nil
	}
	return b, err
}

func response1046(code int, v any) *http.Response {
	raw, _ := json.Marshal(v)
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(raw)))}
}
func instrument1046(t *testing.T, b *bench1046) *mock1046 {
	t.Helper()
	m := &mock1046{source1046: b.m, prefs: map[string][]row1046{}}
	client := mattermost.New("https://synthetic.invalid", "fixture", time.Second)
	// The actual Go client builds every API request. No listener or socket.
	client.HTTP.Transport = localRoundTrip(func(r *http.Request) (*http.Response, error) {
		path := "/api/v4/users/" + m.me.ID + "/preferences"
		if r.URL.Host != "synthetic.invalid" || r.Header.Get("Authorization") != "Bearer fixture" {
			panic("unexpected transport")
		}
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, path+"/in1_"):
			m.reads++
			key := strings.TrimPrefix(r.URL.Path, path+"/")
			if m.fault == "get" || m.fault == "offline" {
				return response1046(503, nil), nil
			}
			if row, ok := m.prefs[key]; ok {
				return response1046(200, row), nil
			}
			if m.fault == "empty" {
				return response1046(200, []row1046{}), nil
			}
			return response1046(404, nil), nil
		case r.Method == "PUT" && r.URL.Path == path:
			m.writes++
			var rows []row1046
			if json.NewDecoder(r.Body).Decode(&rows) != nil || len(rows) != 1 {
				panic("unexpected write")
			}
			row := rows[0]
			category := row["category"]
			if row["user_id"] != m.me.ID || len(row) != 4 || len(category) != 32 || len(row["name"]) != 32 || !strings.HasPrefix(category, "in1_") || strings.Trim(row["value"], "0123456789abcdef.") != "" {
				panic("data outside digest contract")
			}
			if m.fault == "put" {
				return response1046(403, nil), nil
			}
			if m.fault == "ack_only" {
				return response1046(200, nil), nil
			}
			if _, ok := m.prefs[category]; ok {
				panic("overwrite")
			}
			m.prefs[category] = rows
			if m.fault == "lost_put" {
				return nil, errors.New("lost acknowledgement")
			}
			return response1046(200, nil), nil
		default:
			panic("unexpected endpoint")
		}
	})
	m.inputReceipts = client
	b.e.MM = m
	prev := localOutputClient
	t.Cleanup(func() { localOutputClient = prev })
	localOutputClient = func() *http.Client {
		return &http.Client{Transport: localRoundTrip(func(r *http.Request) (*http.Response, error) {
			var q map[string]string
			if r.URL.Path != "/manifest" || json.NewDecoder(r.Body).Decode(&q) != nil {
				panic("unexpected output")
			}
			return response1046(200, localManifest{Schema: 1, SessionID: q["session_id"], RunID: q["run_id"], Stage: "sealed"}), nil
		})}
	}
	return m
}

func save1046(t *testing.T, dir, name string, b *bench1046, m *mock1046) {
	data, err := json.Marshal(outside1046{b.m.posts, b.c.snapshot, m.prefs, b.m.calls})
	if err != nil || os.WriteFile(filepath.Join(dir, name), data, 0600) != nil {
		t.Fatal("synthetic state")
	}
}
func restore1046(t *testing.T, dir, name string) (*bench1046, *mock1046) {
	t.Helper()
	b := benchFor1046(t)
	m := instrument1046(t, b)
	data, err := os.ReadFile(filepath.Join(dir, name))
	var prior outside1046
	if err != nil || json.Unmarshal(data, &prior) != nil {
		t.Fatal("invalid fixture state")
	}
	b.m.posts, b.c.snapshot, m.prefs, b.m.calls = prior.Posts, prior.History, prior.Preferences, prior.Calls
	if fingerprint(b.m.posts[2]) != fingerprint(b.orig) {
		t.Fatal("test boundary changed version")
	}
	start1046(t, b, dir, false)
	return b, m
}
func bootstrap1046(t *testing.T, dir string) {
	b := benchFor1046(t)
	m := instrument1046(t, b)
	start1046(t, b, dir, true)
	save1046(t, dir, "released", b, m)
	b.m.mode = "download"
	if b.poll(t) == nil || len(b.c.attempts) != 0 || b.m.downloads != 1 || b.roster.checks == 0 {
		t.Fatal("failure before first authorized fetch")
	}
	save1046(t, dir, "unread", b, m)
	b.m.mode = ""
	m.fault = "second_projection"
	if b.poll(t) == nil || len(b.c.attempts) != 0 || b.m.downloads != 3 || m.calls != 0 {
		t.Fatalf("projection stage downloads=%d accepted=%d", b.m.downloads, len(b.c.attempts))
	}
	save1046(t, dir, "held", b, m)
	b.m.mode = ""
	m.fault = ""
	b.c.lost = true
	if b.poll(t) == nil {
		t.Fatal("expected lost Submit response")
	}
	b.assertOrig(t, 0)
	s := &b.c.snapshot.Sessions[0]
	s.ExternalKey = b.k.External()
	save1046(t, dir, "accepted", b, m)
	finishOrdinary(b.c, b.k)
	s.Runs[0].Hooks = append(s.Runs[0].Hooks, conversation.Hook{Name: "after_run", Status: "completed", Completeness: "complete"})
	s.Messages[len(s.Messages)-1].Text = "synthetic result"
	b.m.loseReply = true
	_ = b.poll(t)
	if m.loseReply || m.calls != 1 || len(b.c.attempts) != 1 || b.m.posts[len(b.m.posts)-1].Message != "synthetic result" {
		t.Fatalf("delivery count=%d attempts=%d", m.calls, len(b.c.attempts))
	}
	save1046(t, dir, "answer", b, m)
}

func TestDurable1046(t *testing.T) {
	if dir := os.Getenv("DURABLE1046_CHILD"); dir != "" {
		bootstrap1046(t, dir)
		return
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDurable1046$")
	cmd.Env = []string{"DURABLE1046_CHILD=" + dir, "TMPDIR=" + dir, "HOME=" + dir}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("first process: %s", out)
	}
	for _, mode := range []string{"same", "text", "edit", "metadata", "delete", "absent", "remove_link", "swap_order", "new_file", "deleted_file", "other_channel", "bytes", "late", "revoked", "independent", "missing_independent", "historical", "unread", "released", "missing", "missing_file", "duplicate", "owner", "damaged", "bad_tag", "swapped", "get", "wrong_secret", "accepted", "answer"} {
		t.Run(mode, func(t *testing.T) {
			state := "held"
			switch mode {
			case "accepted", "answer", "released", "unread":
				state = mode
			}
			b, m := restore1046(t, dir, state)
			p := &m.posts[2]
			switch mode {
			case "text":
				p.Message += " changed"
			case "edit":
				p.EditAt = p.CreateAt + 1
			case "metadata":
				p.Props = map[string]json.RawMessage{"synthetic": json.RawMessage("true")}
			case "delete":
				p.DeleteAt = p.CreateAt + 1
			case "absent":
				m.posts = m.posts[:2]
			case "remove_link":
				p.FileIDs = p.FileIDs[:1]
			case "swap_order":
				slices.Reverse(p.FileIDs)
			case "new_file":
				file := m.files[p.FileIDs[0]]
				file.ID = strings.Repeat("h", 26)
				m.files[file.ID] = file
				p.FileIDs[0] = file.ID
			case "deleted_file", "other_channel":
				file := m.files[p.FileIDs[0]]
				if mode == "deleted_file" {
					stamp := p.CreateAt + 1
					file.DeleteAt = &stamp
				} else {
					file.ChannelID = strings.Repeat("q", 26)
				}
				m.files[file.ID] = file
			case "bytes", "get":
				m.fault = mode
			case "late":
				m.mode = "late"
			case "revoked":
				b.roster.denied = true
			case "independent":
				p.Message += " changed"
				b.next()
			case "missing_independent":
				clear(m.prefs)
				b.next()
			case "historical":
				b.k.Workflow, b.w.ID = "counsel-legal", "counsel-legal"
				p.Message += " changed"
			case "wrong_secret":
				t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("z", 32))
			case "missing":
				clear(m.prefs)
			case "missing_file":
				for k, rows := range m.prefs {
					if len(rows[0]["value"]) == 129 {
						delete(m.prefs, k)
					}
				}
				m.fault = "bytes"
			case "owner", "duplicate", "damaged", "bad_tag", "swapped":
				var first string
				for k, rows := range m.prefs {
					switch mode {
					case "owner":
						rows[0]["user_id"] = "other"
					case "duplicate":
						m.prefs[k] = append(rows, rows[0])
					case "damaged":
						rows[0]["value"] += "0"
					case "bad_tag":
						// Replace one tag digit and restore the row name. Mere
						// consistency of untrusted envelope fields must not pass.
						value := rows[0]["value"]
						value = value[:len(value)-1] + map[bool]string{true: "1", false: "0"}[strings.HasSuffix(value, "0")]
						rows[0]["value"] = value
						rows[0]["name"] = sum([]byte(value))[:32]
					case "swapped":
						if len(rows[0]["value"]) != 257 {
							continue
						}
						if first == "" {
							first = k
							continue
						}
						m.prefs[k], m.prefs[first] = m.prefs[first], rows
						m.prefs[k][0]["category"] = k
						m.prefs[first][0]["category"] = first
					}
				}
			}
			before, _ := json.Marshal(m.prefs)
			_ = b.poll(t)
			switch mode {
			case "same":
				b.assertOrig(t, 0)
				if b.roster.checks == 0 || m.downloads != 2 || m.reads < 4 || len(m.prefs) != 4 {
					t.Errorf("checks=%d downloads=%d reads=%d receipts=%d", b.roster.checks, m.downloads, m.reads, len(m.prefs))
				}
				// Reconstruct the expected value independently from the
				// synthetic originals, not by reading Engine.checkedInputs.
				w, err := b.e.Config.Route(b.k.Channel, m.channel.Type)
				if err != nil || w == nil {
					t.Fatal("route")
				}
				for i, ref := range b.q.Posts {
					post := m.posts[i+1]
					key := b.k
					key.Root = ref.Root
					var rootVersion string
					for _, v := range m.posts {
						if v.ID == key.Root {
							rootVersion = fingerprint(v)
						}
					}
					raw, _ := json.Marshal([]any{fingerprint(post), rootVersion, key, b.e.Bot.ID, w.AdmissionFrom().UnixMilli(), w.EffectiveRevision, key.Invocation(ref.ID)})
					want := fingerprint(post) + waitingVersion(key, post) + sum(raw) + "."
					slot := attachments.ObjectHash([]string{b.e.SourceID, ref.ID, ""})
					got, err := m.InputReceipt(t.Context(), b.e.Bot.ID, slot)
					if err != nil || len(got) != 257 || !strings.HasPrefix(got, want) {
						t.Fatal("initial seal differs")
					}
				}
				t.Log("first_pass_fingerprints=2 first_pass_seals=2 unchanged=2")
			case "independent", "missing_independent":
				b.assertNext(t, mode == "independent")
			case "accepted", "answer":
				_ = b.poll(t)
				runs := b.c.snapshot.Sessions[0].Runs
				if len(runs) != 1 || len(b.c.attempts) != 0 || len(b.c.submitted) != 0 {
					t.Fatalf("executed again, submits=%d", len(b.c.attempts))
				}
				if mode == "answer" {
					d := runs[0].Deliveries
					if m.calls != 1 || len(d) != 1 || d[0].Status != "confirmed" {
						t.Errorf("publications=%d delivery_receipts=%d", m.calls, len(d))
					}
				} else if m.calls != 0 {
					t.Fatal("unexpected response")
				}
			default:
				if len(b.c.attempts) != 0 || m.calls != 0 {
					t.Errorf("held request escaped, submits=%d publications=%d", len(b.c.attempts), m.calls)
				}
			}
			after, _ := json.Marshal(m.prefs)
			if string(before) != string(after) || m.writes != 0 {
				t.Error("new baseline after restart")
			}
			t.Logf("cold_reads=%d writes=%d submit=%d total_publications=%d", m.reads, m.writes, len(b.c.attempts), m.calls)
		})
	}
}

func TestStorage1046(t *testing.T) {
	for _, mode := range []string{"empty", "lost_put", "put", "get", "ack_only", "warm_change", "warm_bytes", "late_release"} {
		t.Run(mode, func(t *testing.T) {
			b := benchFor1046(t)
			m := instrument1046(t, b)
			m.fault = mode
			start1046(t, b, t.TempDir(), true)
			if mode == "empty" || mode == "lost_put" || mode == "warm_change" || mode == "warm_bytes" {
				for i, c := range b.q.Posts {
					found := false
					for _, rows := range m.prefs {
						if strings.HasPrefix(rows[0]["value"], fingerprint(m.posts[i+1])) && c.ID == m.posts[i+1].ID {
							found = true
						}
					}
					if !found {
						t.Error("closed input digest unavailable")
					}
				}
			}
			if mode == "warm_change" {
				m.posts[2].Message += " changed"
			}
			if mode == "warm_bytes" {
				m.fault = "second_projection"
				_ = b.poll(t)
				m.mode = ""
				m.fault = "bytes"
			}
			if mode == "late_release" {
				m.mode = "download"
				_ = b.poll(t)
				m.mode = ""
			}
			_ = b.poll(t)
			if mode == "lost_put" || mode == "empty" || mode == "late_release" {
				b.assertOrig(t, 0)
				if m.writes != 4 || len(m.prefs) != 4 {
					t.Error("missing verified receipt")
				}
			} else if len(b.c.attempts) != 0 || m.calls != 0 {
				t.Errorf("attempts=%d publications=%d", len(b.c.attempts), m.calls)
			}
			t.Logf("reads=%d writes=%d receipts=%d submit=%d", m.reads, m.writes, len(m.prefs), len(b.c.attempts))
		})
	}
}

// A newer question can cross the history boundary while the original
// receipt is temporarily unreadable. A new process must verify it again.
func TestInputPreferencesRecovery(t *testing.T) {
	dir := t.TempDir()
	bootstrap1046(t, dir)
	for _, mode := range []string{"same", "after_next", "different", "revoked", "missing", "missing_file", "bytes"} {
		t.Run(mode, func(t *testing.T) {
			b, m := restore1046(t, dir, "held")
			m.fault = "offline"
			_ = b.poll(t)
			if n, _, _ := b.e.queues(); n != 1 || m.reads == 0 || m.downloads != 0 || len(b.c.attempts) != 0 || m.calls != 0 {
				t.Fatal("unconfirmed input was used or lost")
			}
			n := 0
			if mode != "same" {
				b.next()
				if err := b.poll(t); err == nil || len(b.c.attempts) != 0 {
					t.Fatal("missing refusal history bypassed")
				}
				// Refusals are readable again. Original input receipts still return 503.
				m.fault = "get"
				_ = b.poll(t)
				b.assertNext(t, false)
				if len(b.c.submitted[0].Envelope.WaitingMentions) != 0 {
					t.Fatal("unverified version added to history")
				}
				finishOrdinary(b.c, b.k)
				b.c.snapshot.Sessions[0].Runs[0].Deliveries = []api.DeliveryAttempt{{Status: "failed", Reason: "audience_revoked"}}
				n++
			}
			prior, _ := json.Marshal(b.c.snapshot.Sessions)
			b.roster.checks = 0
			m.fault = ""
			switch mode {
			case "different":
				m.posts[2].Message += " changed"
			case "revoked":
				b.roster.denied = true
			case "missing":
				clear(m.prefs)
			case "missing_file":
				for k, rows := range m.prefs {
					if len(rows[0]["value"]) == 129 {
						delete(m.prefs, k)
					}
				}
			case "bytes":
				m.fault = mode
			}
			for range 2 {
				_ = b.poll(t)
			}
			if m.writes != 0 || m.calls != 0 {
				t.Fatal("replaced a receipt or published a response")
			}
			if mode == "same" || mode == "after_next" {
				b.assertOrig(t, n)
				if b.roster.checks == 0 || len(b.c.snapshot.Sessions) != n+1 {
					t.Fatal("missing fresh admission")
				}
			} else if len(b.c.attempts) != n || mode == "revoked" && b.roster.checks == 0 {
				t.Fatal("unverified input admitted or access not rechecked")
			}
			if n != 0 {
				after, _ := json.Marshal(b.c.snapshot.Sessions[:n])
				if string(prior) != string(after) {
					t.Fatal("independent history changed")
				}
			}
		})
	}
}
