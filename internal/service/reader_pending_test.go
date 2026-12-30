package service

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

// The first request has a final answer but cannot be released. The group is
// subsequently verified, including the same author asking a new question.
// Admission and delivery use the same journal. No reviewer may answer for the
// group and no ordinary submission may inherit the outstanding private task.
func TestReaderOrdinaryBesidePendingResult(t *testing.T) {
	for _, minute := range []int{48, 53} {
		t.Run(fmt.Sprint(minute), func(t *testing.T) {
			e, c, m, k, w := replyFixture(t, minute)
			c.lost = true
			c.ordinary = true
			if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil || len(c.attempts) != 1 || m.calls != 0 {
				t.Fatal("missing initial acceptance", err)
			}
			if err := os.Rename(c.path, c.path+".held"); err != nil {
				t.Fatal(err)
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
				t.Fatal("unreviewed response or pending work forgotten")
			}
			prior := c.snapshot.Sessions[0].ID

			if minute == 53 {
				e.Replies = nil
			}
			m.users = nil
			next := strings.Repeat("x", 26)
			appendAccessPost(m.accessSource, k, next, m.posts[1].UserID, "@orpheus independent", m.posts[1].CreateAt+65000)
			r.event(mattermost.Event{Post: m.posts[2]})
			j := r.jobs[k]
			if !j.Dirty || j.Retry.Permanent || !j.Retry.At.IsZero() {
				t.Fatalf("new question blocked by earlier review: dirty=%t, suspended=%t, delayed=%t", j.Dirty, j.Retry.Permanent, !j.Retry.At.IsZero())
			}
			work()
			if r.active[k] != 1 || !j.Retry.At.IsZero() {
				t.Fatalf("ordinary work lost reservation or delayed: active=%d delayed=%t", r.active[k], !j.Retry.At.IsZero())
			}
			if len(c.submitted) != 2 || len(c.snapshot.Sessions) != 2 || m.calls != 0 {
				t.Fatalf("ordinary admissions=%d attempts=%d calls=%d", len(c.submitted)-1, len(c.attempts), m.calls)
			}
			p := c.submitted[1]
			if p.Envelope.SingleReply || p.Envelope.AccessProof == nil || p.Envelope.Anchor != next || len(p.Envelope.TriggerIDs) != 1 || p.Session != "" || p.Predecessor != "" || strings.Contains(joinedInput(p.Messages), "notice period") || strings.Contains(joinedInput(p.Messages), c.answer) {
				t.Fatal("ordinary question acquired isolated data")
			}
			finishOrdinary(c.accessAPI, k)
			r.hint(k)
			work()
			if m.calls != 1 || r.jobs[k] == nil || r.active[k] != 0 {
				t.Fatal("ordinary result not published or pending answer forgotten", m.calls)
			}
			var err error
			for range 3 {
				e = restartReader(e)
				err = e.Thread(t.Context(), w, k, m.channel, true)
			}
			ordinary := c.snapshot.Sessions[1].Runs[0].Deliveries
			if len(ordinary) != 1 || ordinary[0].Status != "confirmed" || ordinary[0].ReplyID == nil || len(m.posts) != 4 || *ordinary[0].ReplyID != m.posts[3].ID {
				t.Fatal("missing ordinary receipt")
			}
			if len(c.attempts) != 2 || c.snapshot.Sessions[0].ID != prior || len(c.snapshot.Sessions[0].Runs[0].Deliveries) != 0 || m.calls != 1 || len(m.posts) != 4 || m.posts[3].RootID != k.Root || !strings.Contains(m.posts[3].Message, ordinaryAnswer) || len(m.private) != 0 {
				t.Fatalf("ordinary attempts=%d calls=%d err=%v", len(c.attempts), m.calls, err)
			}
			// A matching independent decision returns. Only release the saved answer.

			e.Replies = loadReplyAuthority()
			if err = os.Rename(c.path+".held", c.path); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				e = restartReader(e)
				err = e.Thread(t.Context(), w, k, m.channel, true)
			}
			if err != nil || len(c.attempts) != 2 || c.claims != 1 || c.receipts != 1 || m.calls != 2 || c.snapshot.Sessions[0].ID != prior {
				t.Fatalf("recovered attempts=%d claims=%d receipts=%d sends=%d err=%v", len(c.attempts), c.claims, c.receipts, m.calls, err)
			}
			t.Logf("same thread: starts=%d ordinary receipts=%d isolated receipts=%d sends=%d", len(c.attempts), len(ordinary), c.receipts, m.calls)
			if minute == 48 {
				if len(m.private) != 0 || len(m.posts) != 5 || m.posts[4].Message != c.answer || m.posts[4].RootID != k.Root {
					t.Fatal("wrong public target")
				}
			} else if len(m.posts) != 4 || len(m.private) != 1 || m.private[0].Message != c.answer {
				t.Fatal("wrong private target")
			}
		})
	}
}

// A missing decision after an ambiguous native write must not erase the
// existing attempt, acknowledge a delivery or justify a second send.
func TestReaderAmbiguousWriteWithPendingReview(t *testing.T) {
	for _, minute := range []int{48, 53} {
		t.Run(fmt.Sprint(minute), func(t *testing.T) {
			e, c, m, k, w := replyFixture(t, minute)
			if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil {
				t.Fatal(err)
			}
			m.loseReply = true
			if err := e.Thread(t.Context(), w, k, m.channel, true); !errors.Is(err, delivery.ErrUnconfirmed) || c.claims != 1 || m.calls != 1 || c.receipts != 0 {
				t.Fatal("missing uncertain delivery", err)
			}
			e = restartReader(e)
			e.Replies = nil
			if err := e.Thread(t.Context(), w, k, m.channel, true); !errors.Is(err, delivery.ErrUnconfirmed) || c.claims != 1 || m.calls != 1 || c.receipts != 0 {
				t.Fatal("unknown write classified as waiting for review", err)
			}
			e = restartReader(e)
			e.Replies = loadReplyAuthority()
			if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil || len(c.attempts) != 1 || c.claims != 1 || m.calls != 1 || c.receipts != 1 {
				t.Fatal("failed to recover the existing receipt", err)
			}
		})
	}
}
