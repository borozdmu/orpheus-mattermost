package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

type duringReview38 struct {
	*readerMM
	notify   func()
	throttle bool
}

func (m *duringReview38) Audience(ctx context.Context, id string) ([]string, error) {
	if f := m.notify; f != nil {
		m.notify = nil
		done := make(chan struct{})
		go func() { defer close(done); f() }()
		<-done
		if m.throttle {
			return nil, &mattermost.HTTPError{Status: 429, RetryAfter: time.Minute}
		}
	}
	return m.readerMM.Audience(ctx, id)
}

// A fresh event arrives after Refresh and before a pending output check returns.
func TestDuringReview38(t *testing.T) {
	fixtureOrigins(t)
	for i, minute := range []int{48, 53} {
		for _, throttle := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/throttle=%t", minute, throttle), func(t *testing.T) {
				e, a, m, k, w, src := recoveryFixture(t, i, minute)
				e.API = recovery38Core{a}
				m.users = nil
				if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil || len(a.attempts) != 1 {
					t.Fatal("missing first input", err)
				}
				finishOrdinary(a, k)
				m.audience = []string{m.bot, reader86}
				next := mattermost.Post{ID: strings.Repeat("x", 26), UserID: reader86, ChannelID: k.Channel, RootID: k.Root, CreateAt: src.CreateAt + 65000, Message: "@orpheus independent"}
				e = restartReader(e)
				r := observationRuntime(e, k)
				r.cfg = e.Config
				r.channels = map[string]mattermost.Channel{k.Channel: m.channel}
				r.jobs[k].Retry = retry{}
				e.Reserve = r.reserve
				var wg sync.WaitGroup
				work := func() {
					j := r.jobs[k]
					j.Working, j.Dirty, r.running = true, false, 1
					r.work(t.Context(), t.Context(), &wg, k, w, m.channel, true)
				}
				hook := &duringReview38{m, func() { r.event(mattermost.Event{Post: next}) }, throttle}
				e.MM = hook
				start := time.Now()
				work()
				j := r.jobs[k]
				if hook.notify != nil || j == nil || !j.Dirty || m.calls != 0 || len(a.attempts) != 1 {
					t.Fatal("notification lost or stale output")
				}
				if throttle {
					if j.Retry.At.Before(start.Add(time.Minute)) {
						t.Fatal("server cooldown lost")
					}
					return
				}
				if !j.Retry.At.IsZero() {
					t.Fatal("independent event delayed by older result")
				}
				m.posts = append(m.posts, next)
				work()
				if len(a.attempts) != 2 || a.submitted[1].Envelope.Anchor != next.ID || m.calls != 0 {
					t.Fatal("independent event not processed")
				}
			})
		}
	}
}
