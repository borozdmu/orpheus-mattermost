package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	api "github.com/orpheus-agents/orpheus/client"
)

type waitMM89 struct {
	*readerMM
	fault              string
	meta               mattermost.FileInfo
	reads, gets, files int
}

func (m *waitMM89) Post(ctx context.Context, id string) (mattermost.Post, error) {
	p, err := m.readerMM.Post(ctx, id)
	if m.fault == "changed_post" && id == m.meta.PostID {
		p.Message += " edited"
	}
	return p, err
}
func (m *waitMM89) Files(ctx context.Context, id string) ([]mattermost.FileInfo, error) {
	m.files++
	if m.fault == "list" {
		return nil, errors.New("list down")
	}
	if id == m.meta.PostID {
		return []mattermost.FileInfo{m.meta}, nil
	}
	return nil, nil
}
func (m *waitMM89) File(ctx context.Context, id string) (mattermost.FileInfo, error) {
	m.gets++
	if m.fault == "metadata" || id != m.meta.ID {
		return mattermost.FileInfo{}, errors.New("unavailable")
	}
	return m.meta, nil
}
func (m *waitMM89) Download(ctx context.Context, id string, n int64) ([]byte, error) {
	m.reads++
	if m.fault == "download" || id != m.meta.ID {
		return nil, errors.New("download unavailable")
	}
	if m.fault == "short_download" {
		return []byte("ab"), nil
	}
	return []byte("abc"), nil
}
func TestWait89(t *testing.T) {
	fixtureOrigins(t)
	for i, where := range []string{"thread", "root"} {
		for _, fault := range []string{"none", "file", "list", "metadata", "download", "reject", "reject_text", "broken_projection", "old_same", "old_changed", "old_changed_reject", "changed_during", "limit", "batch", "changed_post", "short_download", "other_finished"} {
			if i == 1 && strings.HasPrefix(fault, "old_") {
				continue
			}
			t.Run(where+"/"+fault, func(t *testing.T) {
				fault := fault
				finished := fault == "other_finished"
				if finished {
					fault = "download"
				}
				e, core, reader, k, _, src := recoveryFixture(t, i, 48+5*i)
				cfg, err := counselLoad(t, counselRole(counselBase(reader.bot), 99))
				if err != nil {
					t.Fatal(err)
				}
				w, err := cfg.Workflows[0].ForChat(k.Channel)
				if err != nil {
					t.Fatal(err)
				}
				roster := &currentRoster{t: t, ids: []string{author86, reader86}}
				directory := &counselBotDirectory{humans: roster, owner: 99}
				prior, transport := accountDirectoryHTTP, localInputTransport
				defer func() { accountDirectoryHTTP = prior; localInputTransport = transport }()
				accountDirectoryHTTP = &http.Client{Transport: localRoundTrip(func(req *http.Request) (*http.Response, error) {
					data, err := io.ReadAll(req.Body)
					if err != nil {
						t.Fatal(err)
					}
					var q struct {
						Method string
						Params struct {
							IDs []string `json:"external_ids"`
						}
					}
					if json.Unmarshal(data, &q) != nil {
						t.Fatal("request")
					}
					req.Body = io.NopCloser(bytes.NewReader(data))
					// The same directory can resolve the signed past roster. Only the
					// actually observed current roster may pass the fresh grant checks.
					if q.Method == "external.resolve_audience_accounts" {
						old := roster.ids
						defer func() { roster.ids = old }()
						roster.ids = q.Params.IDs
					}
					return directory.RoundTrip(req)
				})}
				reader.users = map[string]mattermost.User{peer86: {ID: peer86, IsBot: true}, registeredBotOne: {ID: registeredBotOne, IsBot: true, Username: "orpheus"}}
				reader.audience = append(reader.audience, peer86, registeredBotOne)
				m := &waitMM89{readerMM: reader, fault: fault, meta: mattermost.FileInfo{ID: strings.Repeat("f", 26), PostID: src.ID, ChannelID: k.Channel, Name: "test.txt", MIME: "text/plain", Size: 3}}
				if fault != "none" && fault != "reject_text" {
					m.posts[len(m.posts)-1].FileIDs = []string{m.meta.ID}
				}
				if fault == "limit" {
					m.meta.Size = w.Files.MaxFileBytes + 1
				}
				if fault == "batch" {
					w.Files.MaxBatchBytes = 2
				}

				change := func() {
					idx := slices.Index(m.audience, reader86)
					if idx < 0 {
						t.Fatal("reader missing")
					}
					m.audience[idx] = extra86
					roster.ids = []string{author86, extra86}
				}
				projections := 0
				localInputTransport = func() *http.Transport {
					x := &http.Transport{}
					x.RegisterProtocol("http", localRoundTrip(func(req *http.Request) (*http.Response, error) {
						if req.URL.Host != "local" || req.URL.Path != "/project" {
							t.Fatal("unexpected projection")
						}
						projections++
						b, _ := io.ReadAll(req.Body)
						code := 200
						if m.fault == "changed_during" && string(b) == "abc" {
							change()
						}
						if (m.fault == "reject" || m.fault == "old_changed_reject") && string(b) == "abc" || m.fault == "reject_text" {
							code = 422
						}
						if m.fault == "broken_projection" {
							return nil, errors.New("down")
						}
						return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader("projected")), Header: make(http.Header)}, nil
					}))
					return x
				}
				e.API, e.Config, e.MM = recovery38Core{core}, cfg, m
				if strings.HasPrefix(fault, "old_") {
					posts := m.posts
					old := posts[0]
					old.Message = "@orpheus earlier"
					old.UserID = author86
					old.CreateAt = src.CreateAt - 90000
					m.posts = []mattermost.Post{old}
					if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil || len(core.attempts) != 1 {
						t.Fatal("old scenario", err, len(core.attempts))
					}
					finishOrdinary(core, k)
					s := &core.snapshot.Sessions[0]
					s.Services = slices.Clone(w.Services)
					s.Runs[0].Deliveries = []api.DeliveryAttempt{{Status: "failed", Reason: "audience_revoked"}}
					if !canContinue(w, *s) {
						t.Fatal("old session not reusable")
					}
					if _, err := protectedContract(s, s.Latest(), w, k); err != nil {
						t.Fatal("old session invalid", err)
					}
					m.posts = append(m.posts, posts[len(posts)-1])
					core.attempts = nil
					projections = 0
					if fault != "old_same" {
						change()
					}
				}
				trace := captureTrace(t, e)
				rt := observationRuntime(e, k)
				rt.cfg = cfg
				rt.jobs[k].Retry = retry{}
				rt.Logger = e.logger
				rt.channels = map[string]mattermost.Channel{k.Channel: m.channel}
				e.Reserve = rt.reserve
				other := k
				other.Root = strings.Repeat("j", 26)
				rt.watchers["other"] = func() {}
				otherSnapshot := conversation.Snapshot{Sessions: []conversation.Session{{ID: "other", Runs: []conversation.Run{{ID: "other-run", SessionID: "other", Status: "running"}}}}}
				var wg sync.WaitGroup
				rt.observe(t.Context(), &wg, other, otherSnapshot)
				work := func() {
					j := rt.jobs[k]
					j.Working = true
					j.Dirty = false
					rt.running = 1
					j.note(src.ID)
					rt.work(t.Context(), t.Context(), &wg, k, w, m.channel, true)
				}
				work()
				if rt.failures.Load() != 0 {
					work()
				}
				otherActive := 1
				if finished {
					otherSnapshot.Sessions[0].Runs[0].Status = "failed"
					otherSnapshot.Sessions[0].Runs = append(otherSnapshot.Sessions[0].Runs,
						conversation.Run{ID: "other-run-2", SessionID: "other", Status: "failed"})
					otherActive = 0
				}
				rt.observe(t.Context(), &wg, other, otherSnapshot)
				counts := map[string]int{}
				after := 0
				seen := false
				for line := range strings.Lines(trace.String()) {
					var row map[string]any
					if err := json.Unmarshal([]byte(line), &row); err != nil {
						t.Fatal(err)
					}
					if cl, ok := row["class"].(string); ok {
						counts[cl]++
					}
					if reason, ok := row["reason"].(string); ok {
						if reason == "trigger_selected" {
							seen = false
						}
						if reason == "tools_resolved" {
							seen = true
						}
						if seen && reason == "identities_resolved" {
							after++
						}
						counts[reason]++
					}
				}
				n, _, u := e.queues()
				t.Logf("cycles=%d sum=%v identities_after=%d inputs=%d pending=%v reserved=%d active_gauge=%d list=%d meta=%d bytes_reads=%d project=%d submits=%d", rt.cycles.Load(), counts, after, n, u > 0, len(rt.active), rt.activeRuns.Load(), m.files, m.gets, m.reads, projections, len(core.attempts))
				if fault == "changed_during" {
					if len(core.attempts) > 0 || counts["audience_changed"] != 1 {
						t.Fatal("roster change lost")
					}
					return
				}
				if fault == "none" || fault == "file" || fault == "old_same" || fault == "old_changed" {
					if len(core.attempts) != 1 || counts["core_accepted"] != 1 {
						t.Fatal("missing admission")
					}
					p := core.attempts[0]
					if (fault == "old_same") != (p.Session != "") {
						t.Fatal("wrong session after roster check")
					}
					if fault == "old_changed" && (!slices.Contains(p.Envelope.AccessProof.AudienceSubjects, extra86) || slices.Contains(p.Envelope.AccessProof.AudienceSubjects, reader86)) {
						t.Fatal("wrong reader")
					}
					if len(p.Envelope.Request.Files) != 0 || len(p.Messages) != 1 || fault != "none" && !strings.Contains(p.Messages[0].Text, projectionBoundary) {
						t.Fatal("missing projected file")
					}

				} else {
					if len(core.attempts) != 0 || counts["tools_resolved"] != 2 || after != 0 || n != 1 || u != 0 || counts["audience"] != 2 || counts["bot_audience"] != 2 || rt.jobs[k].Retry.Permanent || rt.jobs[k].Retry.At.IsZero() || rt.jobs[k].Retry.AudienceWait || m.calls != 0 {
						t.Fatal("different chain")
					}
					expected := map[string]string{
						"changed_post":       "input_source_changed",
						"list":               "input_file_manifest",
						"metadata":           "input_file_unavailable",
						"download":           "input_file_download",
						"short_download":     "input_file_download",
						"limit":              "input_file_limit",
						"batch":              "input_batch_limit",
						"reject":             "input_file_rejected",
						"old_changed_reject": "input_file_rejected",
						"reject_text":        "input_text_rejected",
						"broken_projection":  "input_text_processor",
					}[fault]
					if counts[expected] != 2 || rt.active[k] != 0 || rt.active[other] != otherActive || int(rt.activeRuns.Load()) != otherActive {
						t.Errorf("wrong class or reservation, expected %s and %d active", expected, otherActive)
					}
					// Only transient failures are cleared. Do not remove a file, change a
					// limit, or grant access to simulate a successful recovery.
					switch fault {
					case "limit", "batch", "changed_post", "reject", "reject_text", "old_changed_reject":
						return
					}
					m.fault = ""
					work()
					if len(core.attempts) != 1 || len(core.attempts[0].Messages) != 1 || !strings.Contains(core.attempts[0].Messages[0].Text, projectionBoundary) || len(core.attempts[0].Envelope.Request.Files) != 0 {
						t.Fatal("recovery lost file or submission")
					}
					if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil || len(core.attempts) != 1 || m.calls != 0 {
						t.Fatal("duplicate or output", err)
					}
					t.Logf("recovery submitted=%d replayed=0 projected_file=true", len(core.attempts))
				}
			})
		}
	}
}
