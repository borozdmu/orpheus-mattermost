package service

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

func TestCounselRouteOperator(t *testing.T) {
	testBoundRoute(t, false)
}

func TestOriginalCounselRoute(t *testing.T) {
	testBoundRoute(t, true)
}

func testBoundRoute(t *testing.T, legacy bool) {
	fixtureOrigins(t)
	previous := startupPin
	startupPin = testPin()
	t.Cleanup(func() { startupPin = previous })
	for i, minute := range []int{48, 53} {
		t.Run(fmt.Sprintf("13%02d", minute), func(t *testing.T) {
			e, a, m, k, w, src := recoveryFixture(t, i, minute)
			e.Bot.IsBot = true
			if legacy {
				w.Access.Namespace = "mattermost:counsel"
				w.Mattermost.BaseURL = "https://mattermost.retailcrm.tech"
				e.Config.Workflows[0].Mattermost.BaseURL = w.Mattermost.BaseURL
				e.SourceID = w.Mattermost.Source(e.Bot.ID)
				k.Source = e.SourceID
			}
			pair := startup86Fixture()
			dir := t.TempDir()
			e.Config.WorkflowsDir = dir
			marker := request{Phase: "released", Operation: sum([]byte("op")), Nonce: sum([]byte("boot"))}
			saveStartup(t, dir, marker)
			marker.Posts = pair.req.Posts
			for j := range marker.Posts {
				marker.Posts[j].Bot = e.Bot.ID
			}
			q, err := e.readerQuestion(t.Context(), w, k, src)
			if err != nil {
				t.Fatal(err)
			}
			pub, key, _ := ed25519.GenerateKey(nil)
			_, wrong, _ := ed25519.GenerateKey(nil)
			e.Replies = &ReplyAuthority{t.TempDir(), pub}
			now := time.Now().Unix()
			d := routeDecision{Transition: marker, Index: i + 1, Author: q.Author, QuestionSHA256: sum([]byte(src.Message)), Scope: "question_only", Destination: k.Channel, Issued: now, Until: now + 600}
			mode, dm := "public_text", ""
			if i == 1 {
				mode, dm = "author_dm", m.dm.ID
				d.Scope, d.Destination = "author_sources", dm
			}
			ctx := t.Context()
			signs := 0
			sign := func(_ ed25519.PublicKey, b []byte) ([]byte, error) { signs++; return ed25519.Sign(key, b), nil }
			for _, change := range []func(*routeDecision){
				func(x *routeDecision) { x.Transition.Operation = sum([]byte("different")) },
				func(x *routeDecision) { x.Transition.Nonce = sum([]byte("different")) },
				func(x *routeDecision) { x.Transition.Posts = x.Transition.Posts[:1] },
				func(x *routeDecision) { x.Index = 2 - i },
				func(x *routeDecision) { x.Author.Namespace = "mattermost:company" },
				func(x *routeDecision) { x.Author.ID = reader86 },
				func(x *routeDecision) { x.Author.PrincipalID += "x" },
				func(x *routeDecision) { x.QuestionSHA256 = sum([]byte(src.Message + " ")) },
				func(x *routeDecision) { x.Destination = e.Bot.ID },
				func(x *routeDecision) { x.Until = x.Issued + 1201 },
			} {
				bad := d
				change(&bad)
				if e.approveRoute(ctx, bad, sign) == nil || signs != 0 {
					t.Fatal("unreviewed route signed")
				}
			}
			// Do not accept an arbitrary role even when the decision and
			// configuration agree with one another.
			for _, ns := range []string{"mattermost:company", "mattermost:counsel-other", "mattermost:Counsel", "mattermost:counsel ", "mattermost:counsel", "mattermost:counsel-mattermost-participants"} {
				if ns == q.Author.Namespace {
					continue
				}
				bad := d
				bad.Author.Namespace = ns
				e.Config.Workflows[0].Access.Namespace = ns
				if _, err = e.approvedRoute(ctx, bad); err == nil {
					t.Error("unbound namespace admitted")
				}
				e.Config.Workflows[0].Access.Namespace = q.Author.Namespace
			}
			if legacy {
				endpoint := &e.Config.Workflows[0].Mattermost
				endpoint.BaseURL = "https://another.invalid"
				e.SourceID = endpoint.Source(e.Bot.ID)
				if _, err = e.approvedRoute(ctx, d); err == nil {
					t.Fatal("original namespace accepted on a different installation")
				}
				endpoint.BaseURL = w.Mattermost.BaseURL
				e.SourceID = k.Source
			}
			if e.approveRoute(ctx, d, func(_ ed25519.PublicKey, b []byte) ([]byte, error) { return ed25519.Sign(wrong, b), nil }) == nil {
				t.Fatal("wrong issuer")
			}
			if e.approveRoute(ctx, d, func(_ ed25519.PublicKey, b []byte) ([]byte, error) {
				m.posts[len(m.posts)-1].EditAt = 1
				return ed25519.Sign(key, b), nil
			}) == nil {
				t.Fatal("changed original")
			}
			m.posts[len(m.posts)-1] = src
			if err = e.approveRoute(ctx, d, sign); err != nil {
				t.Fatal("operator refused", err)
			}
			if got, target, err := e.Replies.ChooseReply(ctx, q); err != nil || got != mode || target != dm {
				t.Fatal("consumer refused")
			}
			d.RenewExpired = true
			if e.approveRoute(ctx, d, sign) == nil {
				t.Fatal("overwriting live decision")
			}
			d.RenewExpired = false
			if e.approveRoute(ctx, d, sign) == nil || signs != 1 || m.calls != 0 || len(a.attempts) != 0 {
				t.Fatal("repeat, submission or post")
			}
			verifyApprovedDelivery(t, e, a, m, w, q, mode, dm)
			if signs != 1 {
				t.Fatal("duplicate signature")
			}
		})
	}
}

// Use the decision signed above, including after a restart. Only the Core,
// Provider and native message store are simulated.
func verifyApprovedDelivery(t *testing.T, e *Engine, a *accessAPI, m *readerMM, w config.Workflow, q ReaderQuestion, mode, dm string) {
	t.Helper()
	k := q.Key
	id := k.Invocation(q.Post.ID)
	route := filepath.Join(e.Replies.evidence, id.String()+".route.json")
	seal, err := os.ReadFile(route)
	if err != nil {
		t.Fatal(err)
	}
	c := &readerCore{accessAPI: a, ordinary: true, mode: mode, dm: dm, answer: "Synthetic reviewed answer."}
	c.lost = true
	installRouteDirectory(t, c)
	e.API = c
	if err = e.Thread(t.Context(), w, k, m.channel, true); err != nil || len(c.attempts) != 1 || m.calls != 0 {
		t.Fatal("missing acceptance", err)
	}
	env := c.attempts[0].Envelope
	if !env.SingleReply || env.AccessContext == nil || env.AccessContext.Assignment == nil || env.AccessContext.Subject.ID != q.Author.ID || env.AccessContext.Subject.Namespace != q.Author.Namespace {
		t.Fatal("wrong author")
	}
	raw := bytes.Clone(*env.AccessContext.Assignment)
	task, err := agentcontract.Decode(raw)
	if err != nil || task.Verify(os.Getenv("ORPHEUS_AUDIENCE_SECRET"), time.Now()) != nil ||
		task.InvocationID != id || task.Author != q.Author || task.Author.Namespace != w.Access.Namespace ||
		len(task.Readers) != 1 || task.Readers[0] != q.Author || len(task.Audience.Groups) != 0 || task.PrivateGroup != nil {
		t.Fatal("wrong signed audience")
	}
	c.denied = true
	m.users = nil
	e = restartReader(e)
	r := observationRuntime(e, k)
	r.cfg = e.Config
	r.channels = map[string]mattermost.Channel{k.Channel: m.channel}
	r.jobs[k].Retry = retry{}
	e.Reserve = r.reserve
	var wg sync.WaitGroup
	ctx, stop := context.WithCancel(t.Context())
	defer func() { stop(); wg.Wait() }()
	work := func() {
		t.Helper()
		j := r.jobs[k]
		if j == nil {
			t.Fatal("missing job")
		}
		j.Working, j.Dirty, r.running = true, false, 1
		r.work(ctx, ctx, &wg, k, w, m.channel, true)
	}
	work()
	if r.jobs[k] == nil || !r.jobs[k].Retry.AudienceWait || m.calls != 0 || c.claims != 0 {
		t.Fatal("answer not held")
	}
	next := strings.Repeat("x", 26)
	appendAccessPost(m.accessSource, k, next, reader86, "@orpheus independent", q.Post.CreateAt+65000)
	r.event(mattermost.Event{Post: m.posts[len(m.posts)-1]})
	if j := r.jobs[k]; j == nil || !j.Dirty || j.Retry.Permanent || !j.Retry.At.IsZero() {
		t.Fatal("independent question delayed")
	}
	work()
	if len(c.submitted) != 2 || len(c.attempts) != 2 || c.submitted[1].Envelope.Anchor != next ||
		c.submitted[1].Envelope.AccessProof == nil || strings.Contains(joinedInput(c.submitted[1].Messages), q.Post.Message) || m.calls != 0 {
		t.Fatal("wrong independent input")
	}
	finishOrdinary(a, k)
	r.hint(k)
	work()
	if m.calls != 1 || c.claims != 0 || len(m.private) != 0 || m.posts[len(m.posts)-1].RootID != k.Root || !strings.Contains(m.posts[len(m.posts)-1].Message, ordinaryAnswer) {
		t.Fatal("independent answer missing")
	}
	c.denied = false
	m.loseReply = true
	e = restartReader(e)
	if err = e.Thread(ctx, w, k, m.channel, true); !errors.Is(err, delivery.ErrUnconfirmed) || m.calls != 2 || c.claims != 1 || c.receipts != 0 {
		t.Fatal("lost response was not held", err)
	}
	for range 3 {
		e = restartReader(e)
		if err = e.Thread(ctx, w, k, m.channel, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.attempts) != 2 || len(c.snapshot.Sessions) != 2 || c.choices != 1 || c.claims != 1 || c.receipts != 1 || m.calls != 2 {
		t.Fatal("lost or repeated reply")
	}
	saved, err := os.ReadFile(route)
	stored, _, readErr := readerInput(k, c.snapshot.Sessions[0])
	if err != nil || readErr != nil || !bytes.Equal(seal, saved) || !bytes.Equal(raw, *stored.AccessContext.Assignment) {
		t.Fatal("changed route or assignment signature")
	}
	for _, session := range c.snapshot.Sessions {
		if len(session.Runs) != 1 || len(session.Runs[0].Deliveries) != 1 || session.Runs[0].Deliveries[0].Status != "confirmed" {
			t.Fatal("missing or duplicate receipt")
		}
	}
	if mode == "public_text" {
		if len(m.private) != 0 || m.posts[len(m.posts)-1].RootID != k.Root || m.posts[len(m.posts)-1].Message != c.answer {
			t.Fatal("wrong public target")
		}
	} else if len(m.private) != 1 || m.private[0].ChannelID != dm || m.private[0].Message != c.answer {
		t.Fatal("wrong private target")
	}
}
