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

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	api "github.com/orpheus-agents/orpheus/client"
)

// The directory, projection, file service, chat and Core never leave this test.
// The receiver, history selection, access checks and scheduling are production code.
type source1046 struct {
	*readerMM
	me                     mattermost.User
	mode                   string
	files                  map[string]mattermost.FileInfo
	downloads, projections int
}

func (m *source1046) Me(context.Context) (mattermost.User, error) { return m.me, nil }
func (m *source1046) Thread(_ context.Context, root string) (out []mattermost.Post, err error) {
	for _, p := range m.posts {
		if p.Root() == root {
			out = append(out, p)
		}
	}
	return
}
func (m *source1046) Files(_ context.Context, post string) (out []mattermost.FileInfo, err error) {
	if m.mode == "list" {
		return nil, errors.New("list")
	}
	for _, p := range m.posts {
		if p.ID == post {
			for _, id := range p.FileIDs {
				out = append(out, m.files[id])
			}
		}
	}
	return
}
func (m *source1046) File(_ context.Context, id string) (mattermost.FileInfo, error) {
	f, ok := m.files[id]
	if !ok || m.mode == "metadata" {
		return mattermost.FileInfo{}, errors.New("file")
	}
	return f, nil
}
func (m *source1046) Download(_ context.Context, id string, n int64) ([]byte, error) {
	m.downloads++
	if m.mode == "download" || m.files[id].ID != id {
		return nil, errors.New("download")
	}
	return []byte(id[:3]), nil
}

type bench1046 struct {
	e      *Engine
	m      *source1046
	c      *accessAPI
	k      conversation.Key
	w      config.Workflow
	q      request
	orig   mattermost.Post
	roster *currentRoster
}

func benchFor1046(t *testing.T) *bench1046 {
	t.Helper()
	fixtureOrigins(t)
	old := startupPin
	startupPin = testPin()
	t.Cleanup(func() { startupPin = old })
	e, c, r, k, _, src := recoveryFixture(t, 1, 53)
	cfg, err := counselLoad(t, counselRole(counselBase(r.bot), 99))
	if err != nil {
		t.Fatal(err)
	}
	w, err := cfg.Workflows[0].ForChat(k.Channel)
	if err != nil {
		t.Fatal(err)
	}
	w.MaxConcurrentRuns = 1
	e.Bot.IsBot = true
	e.SourceID = w.Mattermost.Source(e.Bot.ID)
	k.Source = e.SourceID
	sample := startup86Fixture()
	for i := range sample.req.Posts {
		sample.req.Posts[i].Bot = e.Bot.ID
		sample.posts[i+1].Message = src.Message
	}
	sample.req.Nonce = strings.Repeat("a", 64)
	r.posts = sample.posts
	r.users = map[string]mattermost.User{peer86: {ID: peer86, IsBot: true}, registeredBotOne: {ID: registeredBotOne, Username: "orpheus", IsBot: true}}
	r.audience = append(r.audience, peer86, registeredBotOne)
	m := &source1046{readerMM: r, me: e.Bot, files: map[string]mattermost.FileInfo{}}
	for _, prefix := range []string{"f", "g"} {
		id := strings.Repeat(prefix, 26)
		r.posts[2].FileIDs = append(r.posts[2].FileIDs, id)
		m.files[id] = mattermost.FileInfo{ID: id, PostID: src.ID, ChannelID: k.Channel, Name: prefix + ".txt", MIME: "text/plain", Size: 3}
	}
	src = r.posts[2]
	src.FileIDs = slices.Clone(src.FileIDs)
	roster := &currentRoster{t: t, ids: []string{author86, reader86}}
	prev, prevInput := accountDirectoryHTTP, localInputTransport
	t.Cleanup(func() { accountDirectoryHTTP = prev; localInputTransport = prevInput })
	accountDirectoryHTTP = &http.Client{Transport: &counselBotDirectory{humans: roster, owner: 99}}
	localInputTransport = func() *http.Transport {
		tr := &http.Transport{}
		tr.RegisterProtocol("http", localRoundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "local" || req.URL.Path != "/project" {
				t.Fatal("unexpected projection")
			}
			b, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			m.projections++
			isFile := len(b) == 3
			if m.mode == "late" && isFile {
				m.posts[2].UpdateAt++
			}
			if m.mode == "text_io" && !isFile || m.mode == "file_io" && isFile {
				return nil, errors.New("unavailable")
			}
			code := 200
			if m.mode == "text_policy" && !isFile || m.mode == "file_policy" && isFile {
				code = 422
			}
			return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(b))}, nil
		}))
		return tr
	}
	e.API, e.Config, e.MM = recovery38Core{c}, cfg, m
	return &bench1046{e, m, c, k, w, sample.req, src, roster}
}
func (b *bench1046) pin(t *testing.T) {
	if stage := (&Manager{}).checkPair(t.Context(), b.e, b.q); stage != "" {
		t.Fatal("initial check", stage)
	}
}
func (b *bench1046) poll(t *testing.T) error {
	return b.e.Thread(t.Context(), b.w, b.k, b.m.channel, true)
}
func (b *bench1046) next() {
	appendAccessPost(b.m.accessSource, b.k, strings.Repeat("x", 26), reader86, "@orpheus independent", b.orig.CreateAt+65000)
}
func (b *bench1046) assertNext(t *testing.T, needWaiting bool) {
	t.Helper()
	if len(b.c.attempts) != 1 || len(b.c.submitted) != 1 {
		t.Fatalf("independent attempts=%d accepted=%d", len(b.c.attempts), len(b.c.submitted))
	}
	p := b.c.submitted[0]
	if p.Envelope.Anchor != strings.Repeat("x", 26) || len(p.Envelope.TriggerIDs) != 1 || len(p.Messages) != 1 || p.Messages[0].Text != "@orpheus independent" || len(p.Envelope.Request.Files) != 0 || p.Envelope.AccessProof == nil {
		t.Fatal("input mixed or preceding post substituted")
	}
	if needWaiting && !slices.Equal(p.Envelope.WaitingMentions, []string{waitingVersion(b.k, b.orig)}) {
		t.Fatal("waiting proof missing")
	}
	if _, err := b.e.signedThreadInput(b.w, b.k, p.Envelope); err != nil {
		t.Fatal("signature")
	}
}
func (b *bench1046) assertOrig(t *testing.T, idx int) {
	t.Helper()
	if len(b.c.attempts) != idx+1 || len(b.c.submitted) != idx+1 {
		t.Fatalf("attempts=%d accepted=%d", len(b.c.attempts), len(b.c.submitted))
	}
	p := b.c.submitted[idx]
	if p.Envelope.Anchor != b.orig.ID || !slices.Equal(p.Envelope.TriggerIDs, []string{b.orig.ID}) || len(p.Messages) != 1 || p.Messages[0].Text != b.orig.Message+projectionBoundary+"fff"+projectionBoundary+"ggg" || len(p.Envelope.Request.Files) != 0 || !slices.Contains(p.Envelope.Versions, conversation.PostVersion(b.orig)) || p.Envelope.AccessProof == nil || fingerprint(b.m.posts[2]) != fingerprint(b.orig) {
		t.Fatal("source version, order or projected input changed")
	}
	if _, err := b.e.signedThreadInput(b.w, b.k, p.Envelope); err != nil {
		t.Fatal("signature")
	}
}
func TestStages1046(t *testing.T) {
	for _, test := range []struct{ mode, class string }{
		{"list", "input_file_manifest"}, {"metadata", "input_file_unavailable"}, {"download", "input_file_download"},
		{"text_io", "input_text_processor"}, {"file_io", "input_file_processor"}, {"text_policy", "input_text_rejected"}, {"file_policy", "input_file_rejected"},
	} {
		t.Run(test.mode, func(t *testing.T) {
			b := benchFor1046(t)
			b.pin(t)
			b.m.mode = test.mode
			buf := captureTrace(t, b.e)
			r := observationRuntime(b.e, b.k)
			r.cfg = b.e.Config
			r.Logger = b.e.logger
			r.jobs[b.k].Retry = retry{}
			r.channels = map[string]mattermost.Channel{b.k.Channel: b.m.channel}
			b.e.Reserve = r.reserve
			var wg sync.WaitGroup
			j := r.jobs[b.k]
			r.running = 1
			j.Working = true
			j.note(b.orig.ID)
			r.work(t.Context(), t.Context(), &wg, b.k, b.w, b.m.channel, true)
			wg.Wait()
			counts := map[string]int{}
			class := ""
			after := 0
			for line := range strings.Lines(buf.String()) {
				var rec struct{ Reason, Class string }
				if json.Unmarshal([]byte(line), &rec) != nil {
					t.Fatal("bad trace")
				}
				if rec.Class != "" {
					class = rec.Class
				}
				if rec.Reason == "identities_resolved" && counts["tools_resolved"] > 0 {
					after++
				}
				counts[rec.Reason]++
			}
			n, _, u := b.e.queues()
			other := b.k
			other.Root = strings.Repeat("y", 26)
			free := r.reserve(other, b.w)
			t.Logf("audience=%d bot=%d tools=%d identity_after=%d downloads=%d projections=%d class=%s queued=%d unknown=%t submit=%d accepted=%d spare_slot=%t", counts["audience"], counts["bot_audience"], counts["tools_resolved"], after, b.m.downloads, b.m.projections, class, n, u != 0, len(b.c.attempts), counts["core_accepted"], free)
			if counts["audience"] != 1 || counts["bot_audience"] != 1 || counts["tools_resolved"] != 1 || after != 0 || n != 1 || u != 0 || j.Retry.Permanent || j.Retry.At.IsZero() || len(b.c.attempts) != 0 || b.m.calls != 0 || len(b.c.snapshot.Sessions) != 0 || fingerprint(b.orig) != fingerprint(b.m.posts[2]) {
				t.Fatal("different path")
			}
			if class != test.class || !free {
				t.Error("wrong stage or slot still held")
			}
		})
	}
}
func TestIndependent1046(t *testing.T) {
	b := benchFor1046(t)
	b.pin(t)
	b.m.mode = "download"
	if b.poll(t) == nil || len(b.c.attempts) > 0 {
		t.Fatal("missing initial wait")
	}
	b.next()
	_ = b.poll(t)
	b.assertNext(t, true)
	finishOrdinary(b.c, b.k)
	s := &b.c.snapshot.Sessions[0]
	s.Runs[0].Deliveries = []api.DeliveryAttempt{{Status: "failed", Reason: "audience_revoked"}}
	saved, _ := json.Marshal(s)
	b.m.mode = ""
	b.roster.denied = true
	b.roster.checks = 0
	_ = b.poll(t)
	if b.roster.checks == 0 || len(b.c.attempts) != 1 {
		t.Fatal("permissions not rechecked")
	}
	b.roster.denied = false
	_ = b.poll(t)
	b.assertOrig(t, 1)
	now, _ := json.Marshal(&b.c.snapshot.Sessions[0])
	if !bytes.Equal(saved, now) || b.m.calls != 0 {
		t.Fatal("prior history changed")
	}
	t.Log("independent=1 denied_submit=0 recovered=1 ordered_files=2 history_unchanged=true publications=0")
}
