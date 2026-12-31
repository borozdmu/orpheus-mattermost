package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

type textReply91 struct{ *waitMM89 }

func (textReply91) Upload(context.Context, string, string, io.Reader) (mattermost.FileInfo, error) {
	panic("unexpected upload")
}

// Only transport and external services are synthetic. Rebuild the engine
// from the retained Mattermost posts and Core history after acceptance.
func TestSameThread91(t *testing.T) {
	fixtureOrigins(t)
	for _, mode := range []string{"text_runtime", "text_reject", "text_offline", "text_with_file", "normal", "revoked", "lost", "same_batch", "same_author", "root", "runtime", "cold", "passive", "edit", "file_rejected", "missing_metadata", "denied", "revoke_first", "shift", "cold_batch", "attachment_edit", "denied_bot", "delete", "healthy", "restore_denied", "temporary_reader"} {
		t.Run(mode, func(t *testing.T) {
			i := 0
			if mode == "root" {
				i = 1
			}
			textFault := strings.HasPrefix(mode, "text_")
			fault := "download"
			if textFault {
				fault = mode
			}
			if mode == "healthy" {
				fault = ""
			}
			if mode == "file_rejected" {
				fault = "reject"
			}
			if mode == "missing_metadata" {
				fault = "metadata"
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
			m.posts[len(m.posts)-1].FileIDs = []string{m.meta.ID}
			if textFault && mode != "text_with_file" {
				m.posts[len(m.posts)-1].FileIDs = nil
			}
			src = m.posts[len(m.posts)-1]

			localInputTransport = func() *http.Transport {
				x := &http.Transport{}
				x.RegisterProtocol("http", localRoundTrip(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host != "local" || req.URL.Path != "/project" {
						t.Fatal("unexpected projection")
					}
					b, _ := io.ReadAll(req.Body)
					if textFault && m.fault != "" && string(b) == src.Message {
						code := 422
						if mode == "text_offline" {
							code = 503
						}
						return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
					}
					if m.fault == "reject" && string(b) == "abc" {
						return &http.Response{StatusCode: 422, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: make(http.Header)}, nil
				}))
				return x
			}
			output := localOutputClient
			defer func() { localOutputClient = output }()
			localOutputClient = func() *http.Client {
				return &http.Client{Transport: localRoundTrip(func(req *http.Request) (*http.Response, error) {
					var q map[string]string
					if req.URL.Path != "/manifest" || json.NewDecoder(req.Body).Decode(&q) != nil {
						t.Fatal("unexpected output request")
					}
					b, err := json.Marshal(localManifest{Schema: 1, SessionID: q["session_id"], RunID: q["run_id"], Stage: "sealed"})
					if err != nil {
						t.Fatal(err)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: make(http.Header)}, nil
				})}
			}
			e.API, e.Config, e.MM = recovery38Core{core}, cfg, textReply91{m}
			e.SourceID = w.Mattermost.Source(e.Bot.ID)
			k.Source = e.SourceID
			poll := func() error { return e.Thread(t.Context(), w, k, m.channel, true) }
			restart := func() error { e = restartReader(e); return poll() }
			rt := observationRuntime(e, k)
			rt.cfg = cfg
			rt.channels = map[string]mattermost.Channel{k.Channel: m.channel}
			rt.jobs[k].Retry = retry{}
			w.MaxConcurrentRuns = 1
			work := func() {
				var wg sync.WaitGroup
				rt.running = 1
				rt.jobs[k].Working = true
				rt.jobs[k].Dirty = false
				rt.work(t.Context(), t.Context(), &wg, k, w, m.channel, true)
			}
			if mode == "runtime" || mode == "text_runtime" {
				e.Reserve = rt.reserve
				work()
				if rt.jobs[k].Retry.At.IsZero() || len(core.attempts) > 0 || rt.active[k] != 0 {
					t.Fatal("missing initial retry")
				}
			} else if mode != "healthy" {
				err = poll()
				prefix := "input_file_"
				if textFault {
					prefix = "input_text_rejected"
					if mode == "text_offline" {
						prefix = "input_text_processor"
					}
				}
				if !strings.HasPrefix(errorClass(err), prefix) || len(core.attempts) != 0 || m.calls != 0 {
					t.Fatal("first was not held", err)
				}
			}
			second := strings.Repeat("x", 26)
			user := reader86
			originalAudience := slices.Clone(m.audience)
			if mode == "shift" {
				m.audience[slices.Index(m.audience, reader86)] = extra86
				roster.ids = []string{author86, extra86}
				user = extra86
			}
			if mode == "same_author" {
				user = author86
			}
			delay := int64(65000)
			if mode == "same_batch" || mode == "cold_batch" {
				delay = 1
			}
			text := "@orpheus independent"
			if mode == "passive" {
				text = "passive"
			}
			if mode == "edit" {
				m.posts[len(m.posts)-1].EditAt = src.CreateAt + 1
			}
			if mode == "attachment_edit" {
				m.posts[len(m.posts)-1].FileIDs = []string{strings.Repeat("g", 26)}
			}
			if mode == "denied_bot" {
				directory.checks = 0
				directory.mode = "denied"
			}
			if mode == "denied" {
				roster.checks = 0
				roster.denied = true
			}
			appendAccessPost(m.accessSource, k, second, user, text, src.CreateAt+delay)
			core.lost = mode == "lost"
			if mode == "healthy" {
				err = poll()
				if err != nil || len(core.attempts) != 1 || core.attempts[0].Envelope.Anchor != src.ID || len(core.attempts[0].Envelope.WaitingMentions) != 0 {
					t.Fatal("healthy order changed", err)
				}
				return
			}
			if mode == "delete" {
				m.posts[len(m.posts)-1].DeleteAt = src.CreateAt + delay + 1
			}
			if mode == "cold" || mode == "cold_batch" {
				err = restart()
				if errorClass(err) != "input_file_download" || len(core.attempts) > 0 {
					t.Fatal("unexpected admission on cold scan", err)
				}
			}
			if mode == "runtime" || mode == "text_runtime" {
				rt.event(mattermost.Event{Post: src})
				if rt.jobs[k].Retry.At.IsZero() {
					t.Fatal("replay bypassed retry")
				}
				rt.event(mattermost.Event{Post: m.posts[len(m.posts)-1]})
				if !rt.jobs[k].Retry.At.IsZero() {
					t.Error("new mention waiting on old retry")
				}
				work()
			} else {
				err = poll()
			}
			if mode == "passive" || mode == "edit" || mode == "denied" || mode == "denied_bot" || mode == "attachment_edit" || mode == "delete" {
				if len(core.attempts) != 0 || (mode == "denied" && roster.checks == 0) || (mode == "denied_bot" && directory.checks == 0) {
					t.Fatal("admitted a stale or unauthorized input or skipped a check")
				}
				return
			}
			if len(core.attempts) != 1 || len(core.submitted) != 1 {
				t.Fatalf("independent blocked err=%v attempts=%d outputs=%d downloads=%d", err, len(core.attempts), m.calls, m.reads)
			}
			p := core.submitted[0]
			if mode == "shift" && (p.Envelope.AccessProof == nil || !slices.Contains(p.Envelope.AccessProof.AudienceSubjects, extra86) || slices.Contains(p.Envelope.AccessProof.AudienceSubjects, reader86)) {
				t.Fatal("stale audience")
			}
			if mode == "lost" {
				core.snapshot.Sessions[0].ExternalKey = k.External()
				err = restart()
				if len(core.attempts) != 1 || m.calls != 0 {
					t.Fatal("lost response replayed while still running", err)
				}
			}
			if p.Envelope.Anchor != second || !slices.Equal(p.Envelope.TriggerIDs, []string{second}) || len(p.Messages) != 1 || p.Messages[0].Text != text || len(p.Envelope.Request.Files) != 0 || !slices.Equal(p.Envelope.WaitingMentions, []string{waitingVersion(k, src)}) || p.Envelope.AccessProof == nil {
				t.Fatal("mixed inputs or lost proof")
			}
			if _, err := e.signedThreadInput(w, k, p.Envelope); err != nil {
				t.Fatalf("signature err %v source=%v wf=%v", err, k.Source == w.Mattermost.Source(e.Bot.ID), k.Workflow == w.ID)
			}
			finishOrdinary(core, k)
			s := &core.snapshot.Sessions[0]
			s.Runs[0].Hooks = append(s.Runs[0].Hooks, conversation.Hook{Name: "after_run", Status: "completed", Completeness: "complete"})
			s.Messages[len(s.Messages)-1].Text = "second answer"
			old := originalAudience
			revoked := mode == "revoked"
			if revoked {
				m.audience[slices.Index(m.audience, reader86)] = extra86
				roster.ids = []string{author86, extra86}
			}
			if mode == "temporary_reader" {
				m.fail = true
				err = restart()
				if m.calls != 0 || len(core.attempts) != 1 || delivery.AudienceRevoked(s.Runs[0].Deliveries) {
					t.Fatal("temporary outage closed or exposed a response", err)
				}
				m.fail = false
			}
			err = restart()
			want := 1
			if revoked {
				want = 0
			}

			if !revoked && (len(s.Runs[0].Deliveries) != 1 || s.Runs[0].Deliveries[0].Status != "confirmed") {
				t.Fatal("unconfirmed second")
			}
			if m.calls != want || len(core.attempts) != 1 || delivery.AudienceRevoked(s.Runs[0].Deliveries) != revoked || (!revoked && m.posts[len(m.posts)-1].Message != "second answer") {
				t.Fatalf("independent output err=%v attempted=%d sent=%d receipts=%d", err, len(core.attempts), m.calls, len(s.Runs[0].Deliveries))
			}
			m.audience = slices.Clone(old)
			roster.ids = []string{author86, reader86}
			err = restart()
			if m.calls != want || len(core.attempts) != 1 {
				t.Fatal("revived or resubmitted", err)
			}
			m.fault = ""
			if mode == "restore_denied" {
				roster.denied = true
				roster.checks = 0
				err = restart()
				if len(core.attempts) != 1 || roster.checks == 0 {
					t.Fatal("old input not rechecked", err)
				}
				roster.denied = false
			}
			core.lost = true
			err = restart()
			if len(core.attempts) != 2 || len(core.submitted) != 2 {
				t.Fatalf("first lost err=%v submissions=%d", err, len(core.submitted))
			}
			q := core.submitted[1]
			if mode == "shift" && (q.Envelope.AccessProof == nil || !slices.Contains(q.Envelope.AccessProof.AudienceSubjects, reader86) || slices.Contains(q.Envelope.AccessProof.AudienceSubjects, extra86)) {
				t.Fatal("restored file used the wrong readers")
			}
			if q.Envelope.Anchor != src.ID || q.Session != "" || !slices.Equal(q.Envelope.TriggerIDs, []string{src.ID}) || len(q.Messages) != 1 || (len(src.FileIDs) > 0 && !strings.Contains(q.Messages[0].Text, projectionBoundary+"abc")) || (len(src.FileIDs) == 0 && q.Messages[0].Text != src.Message) || strings.Contains(q.Messages[0].Text, "independent") {
				t.Fatal("wrong recovered input")
			}
			if _, err := e.signedThreadInput(w, k, q.Envelope); err != nil {
				t.Fatalf("signature err %v source=%v wf=%v", err, k.Source == w.Mattermost.Source(e.Bot.ID), k.Workflow == w.ID)
			}
			finishOrdinary(core, k)
			s = &core.snapshot.Sessions[1]
			s.Runs[0].Hooks = append(s.Runs[0].Hooks, conversation.Hook{Name: "after_run", Status: "completed", Completeness: "complete"})
			s.Messages[len(s.Messages)-1].Text = "first answer"
			if mode == "revoke_first" {
				m.audience[slices.Index(m.audience, reader86)] = extra86
				roster.ids = []string{author86, extra86}
				err = restart()
				if !delivery.AudienceRevoked(s.Runs[0].Deliveries) || m.calls != 1 {
					t.Fatal("first answer was not revoked", err)
				}
				m.audience = slices.Clone(old)
				roster.ids = []string{author86, reader86}
				for range 3 {
					err = restart()
				}
				if m.calls != 1 || len(core.attempts) != 2 {
					t.Fatal("first answer reopened", err)
				}
				return
			}
			m.loseReply = true
			for range 3 {
				err = restart()
			}

			if m.calls != want+1 || len(core.attempts) != 2 || m.posts[len(m.posts)-1].Message != "first answer" || len(s.Runs[0].Deliveries) != 1 || s.Runs[0].Deliveries[0].Status != "confirmed" {
				t.Fatalf("recovery err=%v attempts=%d outputs=%d", err, len(core.attempts), m.calls)
			}
			t.Logf("submissions=2 second=%d first=1 duplicate=0 revoked=%v", want, revoked)
		})
	}
}
