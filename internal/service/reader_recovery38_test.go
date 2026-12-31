package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	api "github.com/orpheus-agents/orpheus/client"
)

// Keep the delivery record in the Core fixture across receiver restarts.
type recovery38Core struct{ *accessAPI }

func (c recovery38Core) RecordDelivery(ctx context.Context, sid, rid string, id uuid.UUID, b api.DeliveryUpdate) (api.DeliveryDecision, error) {
	d, err := c.fakeAPI.RecordDelivery(ctx, sid, rid, id, b)
	for _, s := range c.snapshot.Sessions {
		if s.ID == sid {
			for i := range s.Runs {
				if s.Runs[i].ID == rid {
					s.Runs[i].Deliveries = []api.DeliveryAttempt{d.Attempt}
				}
			}
		}
	}
	return d, err
}

// Preserve the two distinct source shapes: a reply and a root. Use the
// synthetic directory's identities for exact account-set comparisons.
func recoveryFixture(t *testing.T, i, minute int) (*Engine, *accessAPI, *readerMM, conversation.Key, config.Workflow, mattermost.Post) {
	t.Helper()
	e, a, m, k, w := currentReader(t, minute)
	src := startup86Fixture().posts[i+1]
	src.Message = m.posts[1].Message
	k.Root = src.Root()
	m.posts[1] = src
	if i == 1 {
		m.posts = m.posts[1:]
	}
	if !reviewedQuestion(k, src.ID) || src.UserID != author86 {
		t.Fatal("unreviewed fixture")
	}
	w.Access.IdentityProjection.Subjects[author86] = config.SubjectID("42")
	delete(w.Access.IdentityProjection.Subjects, m.audience[1])
	m.audience[1], m.members[1] = author86, author86
	return e, a, m, k, w, src
}

func TestReviewedRecovery38(t *testing.T) {
	fixtureOrigins(t)
	for i, minute := range []int{48, 53} {
		for _, fault := range []string{"roster", "key_then_denied", "key"} {
			t.Run(fmt.Sprintf("13%02d/%s", minute, fault), func(t *testing.T) {
				e, a, m, k, w, src := recoveryFixture(t, i, minute)
				e.API = recovery38Core{a}
				poll := func() error { e = restartReader(e); return e.Thread(t.Context(), w, k, m.channel, true) }
				if poll() == nil || len(a.attempts) != 0 || m.calls != 0 {
					t.Fatal("initial mismatch was not held")
				}
				m.users = nil
				a.lost = true
				_ = poll()
				if len(a.submitted) != 1 || a.submitted[0].Envelope.Anchor != src.ID {
					t.Fatal("missing initial acceptance")
				}
				finishOrdinary(a, k)
				const original = "Answer to the original question."
				session := &a.snapshot.Sessions[0]
				session.Messages[len(session.Messages)-1].Text = original
				prior := session.Runs[0].ID
				saved := slices.Clone(m.audience)
				oldKey := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
				if fault == "roster" {
					m.audience = []string{m.bot, reader86}
				} else {
					t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("b", 32))
				}
				holdErr := poll()
				_, outputs, _ := e.queues()
				if fault != "roster" {
					if !errors.Is(holdErr, errReviewPending) || outputs != 1 {
						t.Fatalf("technical hold lost: outputs=%d wait=%v", outputs, holdErr)
					}
				} else if holdErr != nil || outputs != 0 || !delivery.AudienceRevoked(a.snapshot.Sessions[0].Runs[0].Deliveries) {
					t.Fatalf("changed roster must close only this output: outputs=%d wait=%v", outputs, holdErr)
				}
				if m.calls != 0 || len(a.attempts) != 1 {
					t.Fatal("early release or duplicate")
				}
				next := strings.Repeat("x", 26)
				appendAccessPost(m.accessSource, k, next, reader86, "@orpheus independent", src.CreateAt+65000)
				err := poll()
				if len(a.attempts) != 2 || len(a.submitted) != 2 || m.calls != 0 {
					t.Fatalf("independent blocked: attempts=%d outputs=%d wait=%v poll=%v", len(a.attempts), m.calls, holdErr, err)
				}
				second := a.submitted[1]
				proof := second.Envelope.AccessProof
				if second.Envelope.Anchor != next || proof == nil || len(second.Envelope.TriggerIDs) != 1 ||
					strings.Contains(joinedInput(second.Messages), "notice period") ||
					slices.Contains(proof.AudienceSubjects, src.UserID) != (fault != "roster") || !slices.Contains(proof.AudienceSubjects, reader86) {
					t.Fatal("wrong new audience or input")
				}
				finishOrdinary(a, k)
				err = poll()
				reply := m.posts[len(m.posts)-1]
				if m.calls != 1 || len(a.attempts) != 2 || reply.ChannelID != k.Channel || reply.RootID != k.Root || reply.Message != ordinaryAnswer {
					t.Fatalf("no independent reply calls=%d err=%v", m.calls, err)
				}
				m.audience = saved
				t.Setenv("ORPHEUS_AUDIENCE_SECRET", oldKey)
				// A restored key alone permits recovery. A confirmed denial is final for this run.
				roster := &currentRoster{t: t, ids: []string{author86, reader86}, denied: fault == "key_then_denied"}
				accountDirectoryHTTP = &http.Client{Transport: localRoundTrip(roster.directory)}
				wantCalls := 1
				if fault == "key" {
					wantCalls = 2
					m.loseReply = true
					err = poll()
					post := m.posts[len(m.posts)-1]
					pending := a.snapshot.Sessions[0].Runs[0].Deliveries
					if err != nil || len(pending) != 1 || pending[0].Status != "uncertain" ||
						pending[0].Reason != "send_unconfirmed" || roster.checks < 2 || m.calls != 2 ||
						post.ChannelID != k.Channel || post.RootID != k.Root || post.Message != original {
						t.Fatalf("unconfirmed recovery calls=%d checks=%d err=%v journal=%v", m.calls, roster.checks, err, pending)
					}
				} else {
					err = poll()
					if err != nil || m.calls != 1 || (roster.checks > 0) != roster.denied ||
						!delivery.AudienceRevoked(a.snapshot.Sessions[0].Runs[0].Deliveries) {
						t.Fatalf("denial not retained calls=%d checks=%d err=%v", m.calls, roster.checks, err)
					}
					roster.denied = false
				}
				roster.checks = 0
				for range 3 {
					if err := poll(); err != nil {
						t.Fatal(err)
					}
				}
				if m.calls != wantCalls || fault != "key" && roster.checks != 0 || len(a.attempts) != 2 || len(m.private) != 0 || a.snapshot.Sessions[0].Runs[0].ID != prior {
					t.Fatalf("after recovery calls=%d attempts=%d checks=%d", m.calls, len(a.attempts), roster.checks)
				}
				for _, s := range a.snapshot.Sessions {
					for _, run := range s.Runs {
						if run.ID == prior && fault != "key" {
							if len(run.Deliveries) != 1 || !delivery.AudienceRevoked(run.Deliveries) {
								t.Fatal("missing durable denial")
							}
							continue
						}
						id := reply.ID
						if run.ID == prior {
							id = m.posts[len(m.posts)-1].ID
						}
						if len(run.Deliveries) != 1 || run.Deliveries[0].Status != "confirmed" ||
							run.Deliveries[0].ReplyID == nil || *run.Deliveries[0].ReplyID != id {
							t.Fatal("lost or mismatched receipt")
						}
					}
				}
			})
		}
	}
}

func TestIsolatedRecovery38(t *testing.T) {
	fixtureOrigins(t)
	for i, minute := range []int{48, 53} {
		for _, fault := range []string{"roster", "key"} {
			t.Run(fmt.Sprintf("13%02d/%s", minute, fault), func(t *testing.T) {
				e, a, m, k, w, src := recoveryFixture(t, i, minute)
				if e.Thread(t.Context(), w, k, m.channel, true) == nil || len(a.attempts) != 0 || m.calls != 0 {
					t.Fatal("missing initial wait")
				}
				e = restartReader(e)
				c := signedReader(t, minute, e, a, m, k, w)
				c.lost, c.ordinary = true, true
				if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil || len(c.attempts) != 1 || m.calls != 0 {
					t.Fatal("acceptance", err)
				}
				prior := a.snapshot.Sessions[0].ID
				m.users = nil
				saved := slices.Clone(m.audience)
				oldKey := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
				if fault == "roster" {
					m.audience = []string{m.bot, reader86}
				} else {
					t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("b", 32))
				}
				e = restartReader(e)
				r := observationRuntime(e, k)
				r.cfg = e.Config
				r.channels = map[string]mattermost.Channel{k.Channel: m.channel}
				r.jobs[k].Retry = retry{}
				e.Reserve = r.reserve
				var wg sync.WaitGroup
				work := func() {
					r.jobs[k].Working, r.jobs[k].Dirty, r.running = true, false, 1
					r.work(t.Context(), t.Context(), &wg, k, w, m.channel, true)
				}
				work()
				if r.jobs[k] == nil || r.jobs[k].Retry.At.IsZero() || c.claims != 0 || m.calls != 0 {
					t.Fatal("lost held reply or unsafe release")
				}
				next := strings.Repeat("x", 26)
				appendAccessPost(m.accessSource, k, next, reader86, "@orpheus independent", src.CreateAt+65000)
				r.event(mattermost.Event{Post: m.posts[len(m.posts)-1]})
				j := r.jobs[k]
				if j.Retry.Permanent || !j.Retry.At.IsZero() {
					t.Errorf("valid new request inherits earlier retry, audience_wait=%t", j.Retry.AudienceWait)
				}
				work()
				if len(c.submitted) != 2 || len(c.attempts) != 2 || c.claims != 0 || m.calls != 0 {
					t.Fatalf("independent blocked or leaked: starts=%d outputs=%d", len(c.attempts), m.calls)
				}
				if r.active[k] != 1 || !j.Retry.At.IsZero() {
					t.Errorf("accepted independent work delayed, active=%d", r.active[k])
				}
				second := c.submitted[1]
				if second.Envelope.SingleReply || second.Envelope.Anchor != next || second.Envelope.AccessProof == nil || len(second.Envelope.TriggerIDs) != 1 || second.Session != "" || strings.Contains(joinedInput(second.Messages), "notice period") {
					t.Fatal("mixed inputs")
				}
				finishOrdinary(a, k)
				r.hint(k)
				work()
				if m.calls != 1 || c.claims != 0 || len(m.private) != 0 || !strings.Contains(m.posts[len(m.posts)-1].Message, ordinaryAnswer) {
					t.Fatal("wrong independent delivery")
				}
				m.audience = saved
				t.Setenv("ORPHEUS_AUDIENCE_SECRET", oldKey)
				checkCount := len(c.probes)
				c.denied = true
				e = restartReader(e)
				_ = e.Thread(t.Context(), w, k, m.channel, true)
				if c.claims != 0 || m.calls != 1 || len(a.attempts) != 2 || len(c.probes) <= checkCount {
					t.Fatal("used revoked authorization")
				}
				c.denied = false
				m.loseReply = true
				e = restartReader(e)
				if err := e.Thread(t.Context(), w, k, m.channel, true); !errors.Is(err, delivery.ErrUnconfirmed) || c.claims != 1 || c.receipts != 0 || m.calls != 2 {
					t.Fatal("missing uncertain native write")
				}
				// Changing the key after a possible write must not reopen delivery.
				t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("z", 32))
				e = restartReader(e)
				if err := e.Thread(t.Context(), w, k, m.channel, true); !errors.Is(err, delivery.ErrUnconfirmed) || c.claims != 1 || c.receipts != 0 || m.calls != 2 {
					t.Fatal("uncertain write misclassified as an unclaimed answer")
				}
				t.Setenv("ORPHEUS_AUDIENCE_SECRET", oldKey)
				var err error
				for range 3 {
					e = restartReader(e)
					err = e.Thread(t.Context(), w, k, m.channel, true)
				}
				if i == 0 && (m.posts[len(m.posts)-1].RootID != k.Root || m.posts[len(m.posts)-1].Message != c.answer) ||
					i == 1 && (len(m.private) != 1 || m.private[0].ChannelID != m.dm.ID || m.private[0].Message != c.answer) {
					t.Fatal("wrong release target")
				}
				if err != nil || len(c.attempts) != 2 || c.claims != 1 || c.receipts != 1 || m.calls != 2 || c.snapshot.Sessions[0].ID != prior || len(m.private) != i {
					t.Fatalf("after recovery: attempts=%d claims=%d receipts=%d sends=%d err=%v", len(c.attempts), c.claims, c.receipts, m.calls, err)
				}
			})
		}
	}
}

// A failed initial signature must not consume the last run slot. Keep the
// exact original in Mattermost until the full group can be admitted again.
func TestBeforeAdmissionRecovery38(t *testing.T) {
	fixtureOrigins(t)
	for i, minute := range []int{48, 53} {
		t.Run(fmt.Sprintf("13%02d", minute), func(t *testing.T) {
			e, a, m, k, w, src := recoveryFixture(t, i, minute)
			e.API = recovery38Core{a}
			w.MaxConcurrentRuns = 1
			roster := &currentRoster{t: t, ids: []string{author86, reader86}}
			accountDirectoryHTTP = &http.Client{Transport: localRoundTrip(roster.directory)}
			log := captureTrace(t, e)
			var wg sync.WaitGroup
			r := observationRuntime(e, k)
			r.cfg = e.Config
			r.channels = map[string]mattermost.Channel{k.Channel: m.channel}
			e.Reserve = r.reserve
			work := func() {
				j := r.jobs[k]
				j.Retry = retry{}
				j.Working, j.Dirty, r.running = true, false, 1
				j.note(src.ID)
				r.work(t.Context(), t.Context(), &wg, k, w, m.channel, true)
			}
			work()
			log.one(t, src.ID, "route", "failed", "member_unconfirmed")
			log.one(t, src.ID, "route", "failed", "audience_unconfirmed")
			if len(a.attempts) != 0 || m.calls != 0 || r.active[k] != 0 || r.jobs[k] == nil {
				t.Fatal("unconfirmed reader consumed capacity or dropped request")
			}
			m.users = nil
			key := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
			t.Setenv("ORPHEUS_AUDIENCE_SECRET", "")
			work()
			if len(a.attempts) != 0 || m.calls != 0 || r.jobs[k] == nil || r.jobs[k].Retry.At.IsZero() {
				t.Fatal("permitted unsigned work or dropped request")
			}
			if r.active[k] != 0 || !r.jobs[k].Retry.AudienceWait {
				t.Errorf("signature failure kept slot=%d or blocked fresh issue", r.active[k])
			}
			t.Setenv("ORPHEUS_AUDIENCE_SECRET", key)
			m.audience = []string{m.bot, reader86}
			roster.ids = []string{reader86}
			next := strings.Repeat("x", 26)
			appendAccessPost(m.accessSource, k, next, reader86, "@orpheus independent", src.CreateAt+65000)
			restart := func() error { e = restartReader(e); return e.Thread(t.Context(), w, k, m.channel, true) }
			if err := restart(); err != nil || len(a.attempts) != 1 || a.submitted[0].Envelope.Anchor != next || !slices.Equal(a.submitted[0].Envelope.WaitingMentions, []string{waitingVersion(k, src)}) {
				t.Fatalf("independent input not separated: %v starts=%d", err, len(a.attempts))
			}
			finishOrdinary(a, k)
			_ = restart()
			if m.calls != 1 || len(a.attempts) != 1 {
				t.Fatal("independent output missing")
			}
			m.audience = append(m.audience, author86)
			roster.ids = append(roster.ids, author86)
			roster.denied = true
			roster.checks = 0
			_ = restart()
			if len(a.attempts) != 1 || m.calls != 1 || roster.checks == 0 {
				t.Fatal("revocation not checked")
			}
			roster.denied = false
			roster.checks = 0
			a.lost = true
			_ = restart()
			if roster.checks < 2 || len(a.attempts) != 2 || len(a.submitted) != 2 || a.submitted[1].Envelope.Anchor != src.ID || len(a.submitted[1].Envelope.TriggerIDs) != 1 || a.submitted[1].Envelope.AccessContext.InvocationID != k.Invocation(src.ID) {
				t.Fatalf("saved question not restored checks=%d starts=%d", roster.checks, len(a.attempts))
			}
			finishOrdinary(a, k)
			m.loseReply = true
			for range 3 {
				_ = restart()
			}
			if len(a.attempts) != 2 || m.calls != 2 || len(m.private) != 0 || len(a.snapshot.Sessions) != 2 || len(a.snapshot.Sessions[1].Runs[0].Deliveries) != 1 || a.snapshot.Sessions[1].Runs[0].Deliveries[0].Status != "confirmed" {
				t.Fatal("repeated accepted work or missing receipt")
			}
		})
	}
}
