package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

func TestFreshRequestDuringPublicationBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, seed, mm, _, key := fixture(t)
		w := e.Config.Workflows[0]
		if err := e.Thread(t.Context(), w, key, mattermost.Channel{Type: "O"}, true); err != nil {
			t.Fatal(err)
		}
		session := &seed.snapshot.Sessions[0]
		run := &session.Runs[0]
		run.Status, run.FinalMessageID = "completed", "final"
		session.Messages = append(session.Messages, conversation.Message{ID: "final", RunID: run.ID,
			Role: "assistant", Kind: "answer", Text: "result", Position: 1})
		e.SourceID = key.Source
		e.Config.Workflows[0].PollInterval = config.Duration(time.Second)
		e.Config.Workflows[0].FullReconcileInterval = config.Duration(2 * time.Second)
		e.Config.Workflows[0].MaxConcurrentRuns = 1
		source := &permanentSource{schedulerSource: &schedulerSource{bot: mm.bot, channel: key.Channel,
			events: make(chan mattermost.Event, 8), posts: mm.posts}, err: errors.New("temporary delivery error")}
		api := &schedulerAPI{snapshots: map[conversation.Key]conversation.Snapshot{key: seed.snapshot},
			reads: map[string]int{}, started: make(chan string, 8)}
		e.MM, e.API = source, discoveredAPI{api}
		r := &Runtime{Engine: e, Logger: slog.New(slog.DiscardHandler)}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		defer func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		if source.attempts.Load() != 1 {
			t.Fatal("expected initial publication failure")
		}
		r.mu.Lock()
		r.jobs[key].Retry.At = time.Now().Add(4 * time.Minute)
		r.mu.Unlock()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		const fresh = "nnnnnnnnnnnnnnnnnnnnnnnnnn"
		source.add(mattermost.Post{ID: fresh, ChannelID: key.Channel, UserID: "hhhhhhhhhhhhhhhhhhhhhhhhhh",
			CreateAt: time.Now().UnixMilli(), Message: "@orpheus new request"})
		synctest.Wait()
		select {
		case got := <-api.started:
			if got != fresh {
				t.Fatalf("unexpected admitted root %s", got)
			}
		default:
			t.Fatal("an unrelated terminal run in delivery backoff blocked fresh input")
		}
		if source.attempts.Load() != 1 {
			t.Fatal("rediscovery retried delivery before its deadline")
		}
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		if source.attempts.Load() < 2 {
			t.Fatal("the original delivery retry was lost")
		}
	})
}

func TestSnapshotFailureDuringDeliveryBackoffKeepsCapacityUnknown(t *testing.T) {
	e, _, _, _, key := fixture(t)
	e.API = failedSnapshot{err: errors.New("cannot observe sessions")}
	r := observationRuntime(e, key)
	deadline := time.Now().Add(4 * time.Minute)
	r.jobs[key].Retry = retry{At: deadline, Failures: 2}
	var wg sync.WaitGroup
	runThreadWork(t, r, &wg, key)
	fresh := key
	fresh.Root = "nnnnnnnnnnnnnnnnnnnnnnnnnn"
	retry := r.jobs[key].Retry
	if !retry.SnapshotFailed || retry.At.Before(deadline) || !r.unknown[key] || r.reserve(fresh, e.Config.Workflows[0]) {
		t.Fatal("a failed capacity read must retain its backoff and block new runs")
	}
}
