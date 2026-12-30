package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
)

type deletionAPI struct {
	*accessAPI
	cancelErr error
}

func (a deletionAPI) Watch(ctx context.Context, _ string, _ func()) error {
	<-ctx.Done()
	return ctx.Err()
}
func (a deletionAPI) Cancel(context.Context, string, string) error { a.cancelled++; return a.cancelErr }

type deletedThread struct {
	*accessSource
	status int
}

func (m *deletedThread) Thread(ctx context.Context, id string) ([]mattermost.Post, error) {
	if m.status != 0 {
		return nil, &mattermost.HTTPError{Status: m.status}
	}
	return m.accessSource.Thread(ctx, id)
}

func TestDeletedAcceptedTrace(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		cancelErr error
		response  string
		suspended bool
	}{
		{"active", 404, nil, "cancel_acknowledged", true},
		{"completed during cancellation", 404, nil, "cancel_acknowledged", true},
		{"already finished", 404, nil, "", true},
		{"other run", 404, nil, "", true},
		{"unavailable", 403, nil, "cancel_acknowledged", false},
		{"unknown", 404, errors.New(traceSecret), "cancel_unconfirmed", false},
		{"too late", 404, &orpheus.Error{Status: 409, Code: "run_not_cancellable"}, "run_not_cancellable", true},
		{"replay", 404, nil, "", true},
		{"readable", 0, nil, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, a, mm, _, k, w := protectedFixture(t)
			e.SourceID = k.Source
			w.PrivateChannels = true
			e.Config.Workflows[0] = w
			m := &deletedThread{accessSource: mm}
			e.MM = m
			e.API = deletionAPI{a, tc.cancelErr}
			buf := captureTrace(t, e)
			rt := Runtime{Engine: e, Logger: slog.New(slog.DiscardHandler), cfg: e.Config,
				channels: map[string]mattermost.Channel{k.Channel: mm.channel}, jobs: map[conversation.Key]*scheduled{},
				active: map[conversation.Key]int{}, watchers: map[string]context.CancelFunc{}, watchKeys: map[string]conversation.Key{}}
			var wg sync.WaitGroup
			ctx, stop := context.WithCancel(t.Context())
			defer func() { stop(); wg.Wait() }()
			dispatch := func() {
				t.Helper()
				j := rt.jobs[k]
				if j == nil {
					t.Fatal("not scheduled")
				}
				j.Dirty = false
				j.Working = true
				rt.running++
				rt.work(ctx, ctx, &wg, k, w, mm.channel, true)
			}
			original := mm.posts[0]
			rt.event(mattermost.Event{Post: original})
			dispatch()
			buf.one(t, k.Root, "run", "started", "core_accepted")
			s := &a.snapshot.Sessions[0]
			r := &s.Runs[0]
			if tc.name == "already finished" || tc.name == "other run" {
				r.Status = "completed"
				if tc.name == "other run" {
					s.Runs = append(s.Runs, conversation.Run{ID: "other", SessionID: s.ID, Status: "running"})
				}
			}
			m.status = tc.status
			if tc.name == "replay" {
				rt.discoveredJob(ctx, rt.epoch, k, w, false, k.Root)
			} else {
				for range 2 {
					rt.event(mattermost.Event{Post: original, Deleted: true})
				}
			}
			dispatch()
			check := func(stage, result, reason string, want bool) {
				t.Helper()
				n, record := buf.count(t, k.Root, stage, result, reason)
				if record["run_id"] != "" || record["reply_id"] != "" {
					t.Fatal("unexpected identifiers in deletion trace")
				}
				if n > 1 || (n == 1) != want {
					t.Errorf("got %d %s, wanted present=%t", n, reason, want)
				}
			}
			blocked := tc.status != 0 && tc.name != "replay"
			check("route", "failed", "thread_not_found", blocked && tc.status == 404)
			check("route", "failed", "thread_read_denied", blocked && tc.status == 403)
			check("queue", "failed", "thread_suspended", blocked && tc.suspended)
			check("run", "waiting", "cancel_requested", tc.response != "")
			check("run", "seen", "cancel_acknowledged", tc.response == "cancel_acknowledged")
			check("run", "uncertain", "cancel_unconfirmed", tc.response == "cancel_unconfirmed")
			check("run", "skipped", "run_not_cancellable", tc.response == "run_not_cancellable")
			check("run", "seen", "cancel_confirmed", false)
			if rt.jobs[k].Retry.Permanent != tc.suspended || len(a.attempts) != 1 || mm.calls != 0 {
				t.Fatal("unexpected scheduler or publication side effect")
			}
			if tc.name == "active" || tc.name == "too late" || tc.name == "completed during cancellation" {
				r.Status = "cancelling"
				dispatch()
				check("run", "seen", "cancel_confirmed", false)
				r.Status = "cancelled"
				if tc.name == "completed during cancellation" {
					r.Status = "completed"
				}
				dispatch()
				dispatch()
				check("run", "seen", "cancel_confirmed", tc.name == "active")
				check("run", "seen", "finished_without_cancel", tc.name == "completed during cancellation")
				if a.cancelled != 1 || len(a.attempts) != 1 || mm.calls != 0 {
					t.Fatal("duplicate cancellation, admission, or publication")
				}
			}
		})
	}
}
