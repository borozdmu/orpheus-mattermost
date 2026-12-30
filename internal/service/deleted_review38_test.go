package service

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

type missingReviewRoot38 struct{ *readerMM }

func (m missingReviewRoot38) Thread(context.Context, string) ([]mattermost.Post, error) {
	return nil, &mattermost.HTTPError{Status: 404}
}

// A completed answer is waiting for proof. Distinguish loss of the thread
// from removal of just the trigger while another user can still ask.
func TestDeletedDuringReview38(t *testing.T) {
	fixtureOrigins(t)
	for i, minute := range []int{48, 53} {
		for _, isolated := range []bool{false, true} {
			for _, fault := range []string{"roster", "key"} {
				t.Run(fmt.Sprintf("root=%t/isolated=%t/%s", i == 1, isolated, fault), func(t *testing.T) {
					e, a, m, k, w, src := recoveryFixture(t, i, minute)
					if isolated {
						c := signedReader(t, minute, e, a, m, k, w)
						c.ordinary = true
					} else {
						e.API = recovery38Core{a}
						m.users = nil
					}
					if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil || len(a.attempts) != 1 || m.calls != 0 {
						t.Fatal("initial acceptance", err)
					}
					if !isolated {
						finishOrdinary(a, k)
					}
					prior := a.snapshot.Sessions[0].Runs[0].ID
					m.users = nil
					saved := slices.Clone(m.audience)
					oldKey := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
					if fault == "roster" {
						m.audience = []string{m.bot, reader86}
					} else {
						t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("b", 32))
					}
					e = restartReader(e)
					buf := captureTrace(t, e)
					r := observationRuntime(e, k)
					r.cfg = e.Config
					r.channels = map[string]mattermost.Channel{k.Channel: m.channel}
					j := r.jobs[k]
					j.Retry = retry{}
					e.Reserve = r.reserve
					var wg sync.WaitGroup
					ctx, stop := context.WithCancel(t.Context())
					defer func() { stop(); wg.Wait() }()
					work := func() {
						t.Helper()
						if j = r.jobs[k]; j == nil {
							t.Fatal("review dropped")
						}
						j.Working, j.Dirty, r.running = true, false, 1
						r.work(ctx, ctx, &wg, k, w, m.channel, true)
					}
					work()
					if m.calls != 0 || len(a.attempts) != 1 {
						t.Fatal("output released or execution repeated during review")
					}
					revoked := !isolated && fault == "roster"
					if revoked {
						ds := a.snapshot.Sessions[0].Runs[0].Deliveries
						if j.Retry.AudienceWait || len(ds) != 1 || ds[0].Reason != "audience_revoked" || ds[0].Status != "failed" || ds[0].ReplyID != nil {
							t.Fatal("confirmed change did not stop the original delivery")
						}
					} else if !j.Retry.AudienceWait {
						t.Error("review wait not recognized")
					}
					if src.ID == k.Root {
						e.MM = missingReviewRoot38{m}
					} else {
						m.posts = slices.DeleteFunc(m.posts, func(p mattermost.Post) bool { return p.ID == src.ID })
					}
					r.event(mattermost.Event{Post: src, Deleted: true})
					work()
					if m.calls != 0 || len(a.attempts) != 1 || a.cancelled != 0 || len(m.private) != 0 {
						t.Fatal("publication, resubmission or cancellation")
					}
					buf.one(t, src.ID, "received", "seen", "deleted")
					if n, _ := buf.count(t, src.ID, "run", "waiting", "cancel_requested"); n != 0 {
						t.Fatal("spurious cancellation")
					}
					if src.ID == k.Root {
						if !j.Retry.Permanent {
							t.Fatal("missing root not suspended")
						}
						work()
						buf.one(t, src.ID, "route", "failed", "thread_not_found")
						buf.one(t, src.ID, "queue", "failed", "thread_suspended")
						if m.calls != 0 || len(a.attempts) != 1 || a.cancelled != 0 {
							t.Fatal("duplicate on suspension")
						}
						return
					}
					if n, _ := buf.count(t, src.ID, "route", "failed", "thread_not_found"); n != 0 || j.Retry.Permanent {
						t.Fatal("readable thread suspended")
					}
					next := strings.Repeat("x", 26)
					appendAccessPost(m.accessSource, k, next, reader86, "@orpheus independent", src.CreateAt+65000)
					r.event(mattermost.Event{Post: m.posts[len(m.posts)-1]})
					if !j.Retry.At.IsZero() {
						t.Fatal("new question delayed")
					}
					work()
					if len(a.attempts) != 2 || len(a.submitted) != 2 || a.submitted[1].Envelope.Anchor != next || m.calls != 0 {
						t.Fatal("independent blocked or wrong request")
					}
					q := a.submitted[1]
					if q.Envelope.AccessProof == nil || !slices.Equal(q.Envelope.TriggerIDs, []string{next}) || strings.Contains(joinedInput(q.Messages), src.Message) {
						t.Fatal("unproved or mixed independent request")
					}
					finishOrdinary(a, k)
					r.hint(k)
					work()
					if m.calls != 1 || len(m.private) != 0 || len(a.attempts) != 2 || m.posts[len(m.posts)-1].RootID != k.Root || !strings.Contains(m.posts[len(m.posts)-1].Message, ordinaryAnswer) {
						t.Fatalf("independent response: calls=%d attempts=%d", m.calls, len(a.attempts))
					}
					independentReply := m.posts[len(m.posts)-1].ID
					m.audience = saved
					t.Setenv("ORPHEUS_AUDIENCE_SECRET", oldKey)
					if revoked {
						// A settled revocation needs no timer. Simulate a fresh hint.
						r.hint(k)
					}
					work()
					for range 2 {
						r.event(mattermost.Event{Post: src, Deleted: true})
						work()
					}
					if len(a.attempts) != 2 || len(m.private) != 0 || a.cancelled != 0 || a.snapshot.Sessions[0].Runs[0].ID != prior {
						t.Fatal("wrong recipient, cancelled or repeated execution")
					}
					first := a.snapshot.Sessions[0].Runs[0].Deliveries
					second := a.snapshot.Sessions[1].Runs[0].Deliveries
					if len(second) != 1 || second[0].Status != "confirmed" || second[0].ReplyID == nil || *second[0].ReplyID != independentReply {
						t.Fatal("missing independent receipt")
					}
					switch {
					case revoked:
						if m.calls != 1 || len(first) != 1 || first[0].Status != "failed" || first[0].Reason != "audience_revoked" || first[0].ReplyID != nil {
							t.Fatal("revocation lost after removal or recovery")
						}
					case isolated:
						// Single-reply verification must re-read the removed question.
						if m.calls != 1 || len(first) != 0 || !j.Retry.AudienceWait {
							t.Fatal("isolated answer released or lost")
						}
					case m.calls != 2 || len(first) != 1 || first[0].Status != "confirmed" || first[0].ReplyID == nil || *first[0].ReplyID == independentReply || *first[0].ReplyID != m.posts[len(m.posts)-1].ID:
						t.Fatal("ordinary answer did not resume exactly once")
					}
				})
			}
		}
	}
}
