package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
)

type retry struct {
	At             time.Time
	Failures       int
	Permanent      bool // Stop reconciliation, but keep observing run capacity.
	SnapshotFailed bool
	InputWait      bool // A text mention may proceed while an earlier input is unavailable.
	AudienceWait   bool // A fresh mention need not wait for an older admission retry.
}
type scheduled struct {
	deletedIDs                   []string
	cancellation                 *cancelTrace
	traceIDs                     []string
	Cancel                       context.CancelFunc
	Workflow                     config.Workflow
	Working, Dirty, CapacityWait bool
	Order                        uint64
	Next                         time.Time
	Retry                        retry
}

const maxQueuedThreads = 4096

func statePartition(w config.Workflow) string {
	return w.ID + "\n" + strings.Join(w.IncludeIDs, ",")
}

type Runtime struct {
	history                                        map[conversation.Key]string
	Engine                                         *Engine
	Logger                                         *slog.Logger
	Reload                                         <-chan config.Config
	ready                                          atomic.Bool
	cycles, failures, reconnects, retries          atomic.Uint64
	cycleNanos, lastSuccess, replayLag, activeRuns atomic.Int64
	mu                                             sync.Mutex
	cfg                                            config.Config
	jobs                                           map[conversation.Key]*scheduled
	channels                                       map[string]mattermost.Channel
	active                                         map[conversation.Key]int
	unknown                                        map[conversation.Key]bool
	watchers                                       map[string]context.CancelFunc
	watchKeys                                      map[string]conversation.Key
	retired                                        map[string]config.Workflow
	digests                                        map[conversation.Key]string
	skipped                                        map[string]map[string]int64
	scanned                                        map[string]time.Time
	discovered                                     map[string]time.Time
	wake                                           chan struct{}
	sequence, epoch                                uint64
	running                                        int
	scanning, discovering, initialized             bool
	scanAt                                         time.Time
}

func (r *Runtime) notify() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// enqueue requires mu. Events coalesce while a thread is already running.
func (r *Runtime) enqueue(key conversation.Key, w config.Workflow) bool {
	if j := r.jobs[key]; j != nil {
		j.Dirty = true
		return true
	}
	if len(r.jobs) >= maxQueuedThreads {
		r.scanAt = time.Time{}
		return false
	}
	r.sequence++
	r.jobs[key] = &scheduled{Workflow: w, Dirty: true, Order: r.sequence}
	return true
}
func (r *Runtime) hint(key conversation.Key) {
	r.mu.Lock()
	if j := r.jobs[key]; j != nil {
		j.Dirty = true
	} else {
		if w := r.cfg.StateWorkflow(key.Workflow, key.Channel); w != nil && !slices.Contains(w.HistoryNamespaces, key.Workflow) {
			target, selected := r.historical(key, *w)
			r.enqueue(target, selected)
		} else if ch, ok := r.channels[key.Channel]; ok {
			if w, err := r.cfg.Route(ch.ID, ch.Type); err == nil && w != nil {
				candidate := key
				candidate.Workflow = w.ID
				target, selected := r.historical(candidate, *w)
				if target == key {
					r.enqueue(key, selected)
				}
			}
		}
	}
	r.mu.Unlock()
	r.notify()
}
func (r *Runtime) event(event mattermost.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := event.Post
	if p.ID == "" {
		r.scanAt = time.Time{}
		r.notify()
		return
	}
	trace := r.Engine.trace(conversation.Key{Channel: p.ChannelID, Root: p.Root()}, p.ID)
	if p.UserID == r.Engine.Bot.ID && !event.Deleted {
		return
	}
	source := "websocket"
	if event.Deleted {
		source = "deleted"
	}
	ch, ok := r.channels[p.ChannelID]
	if !ok {
		trace.log("received", "seen", source)
		trace.log("route", "waiting", "channel_discovery")
		r.scanAt = time.Time{}
		r.notify()
		return
	}
	w, err := r.cfg.Route(ch.ID, ch.Type)
	if err != nil {
		trace.log("received", "seen", source)
		trace.log("route", "failed", "routing_error")
		return
	}
	if w == nil {
		trace.log("received", "seen", source)
		trace.log("route", "skipped", "channel_not_routed")
		return
	}
	key := conversation.Key{Source: r.Engine.SourceID, Workflow: w.ID, Channel: ch.ID, Root: p.Root()}
	key, selected := r.historical(key, *w)
	w = &selected
	// Passive posts only need immediate work in an already observed thread.
	if r.jobs[key] == nil && r.active[key] == 0 && !event.Deleted {
		if reason := candidateSkip(p, ch, *w, r.Engine.Bot, r.cfg.AutoContinueFrom); reason != "" {
			r.traceSkip(p, source, reason)
			return
		}
	}
	trace.log("received", "seen", source)
	if r.enqueue(key, *w) {
		j := r.jobs[key]
		j.note(p.ID)
		if event.Deleted && !slices.Contains(j.deletedIDs, p.ID) {
			j.deletedIDs = append(j.deletedIDs, p.ID)
		}
		freshText := j.Retry.InputWait && len(p.FileIDs) == 0 && waitingVersion(key, p) != r.Engine.waitingInput(key)
		if (j.Retry.AudienceWait || freshText) && !j.Retry.Permanent && !event.Deleted &&
			candidateSkip(p, ch, *w, r.Engine.Bot, r.cfg.AutoContinueFrom) == "" &&
			conversation.AddressesBot(p.Message, *w, r.Engine.Bot.Username) {
			j.Retry.At = time.Time{}
			j.Retry.AudienceWait = false
			j.Retry.InputWait = false
		}
		switch {
		case w.Draining:
			trace.log("queue", "waiting", "draining")
		case j.Retry.Permanent:
			trace.log("queue", "waiting", "thread_suspended")
		default:
			trace.log("queue", "waiting", "queued")
		}
	} else {
		trace.log("queue", "waiting", "queue_full")
	}
	r.notify()
}
func candidateSkip(p mattermost.Post, ch mattermost.Channel, w config.Workflow, bot mattermost.User, autoContinueFrom time.Time) string {
	switch {
	case p.DeleteAt != 0:
		return "deleted"
	case p.UserID == bot.ID:
		return "own_post"
	case w.Access.ReceiveOnly(p.UserID):
		return "receive_only"
	case strings.HasPrefix(p.Type, "system_"):
		return "system_post"
	case p.CreateAt < w.AdmissionFrom().UnixMilli():
		return "before_cutover"
	case strings.TrimSpace(p.Message) == "" && len(p.FileIDs) == 0:
		return "empty_post"
	case ch.Type == "D" || !*w.StartOnMention || conversation.AddressesBot(p.Message, w, bot.Username) || conversation.AutoContinueCandidate(p, ch, w, bot, autoContinueFrom):
		return ""
	default:
		return "no_trigger"
	}
}

func (j *scheduled) note(id string) {
	if !slices.Contains(j.traceIDs, id) {
		j.traceIDs = append(j.traceIDs, id)
	}
}
func (r *Runtime) Handler() http.Handler {
	mux := http.NewServeMux()
	registerSchedules(mux, r.Logger, func(source string) *Runtime {
		if r.Engine.SourceID == source {
			return r
		}
		return nil
	})
	mux.Handle("POST /internal/audience/confirm", withPublishedDraft(audienceConfirmationHandler(r.Logger, r.Engine.confirmExternal, r.Engine.confirmReportStage), func(source string) *Engine {
		if r.Engine.SourceID == source {
			return r.Engine
		}
		return nil
	}))
	health := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	mux.HandleFunc("GET /health", health)
	mux.HandleFunc("GET /healthz", health)
	ready := func(w http.ResponseWriter, _ *http.Request) {
		if !r.ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
	mux.HandleFunc("GET /readyz", ready)
	mux.HandleFunc("GET /ready", ready)
	mux.Handle("GET /metrics", metricsHandler([]metricSource{{runtime: r}}, false))
	return mux
}
func reloadCompatible(a, b config.Config) bool {
	return config.ValidateStateRefs(b.Workflows) == nil && config.SameStateRefs(a.Workflows, b.Workflows) && a.KeepUnroutedPrivateMemberships == b.KeepUnroutedPrivateMemberships && a.Transcription == b.Transcription && a.Orpheus == b.Orpheus && a.AgentBoxAPIURL == b.AgentBoxAPIURL && a.AutoContinueFrom.Equal(b.AutoContinueFrom) && a.Listen == b.Listen && a.HTTPTimeout == b.HTTPTimeout && a.MaxRequestBytes == b.MaxRequestBytes
}
func errorClass(err error) string {
	if failure, ok := errors.AsType[unsubmittedInput](err); ok {
		if step, ok := errors.AsType[inputStep](failure.error); ok {
			return string(step)
		}
		return "input_preparation"
	}
	switch {
	case errors.Is(err, delivery.ErrConflict):
		return "delivery_conflict"
	case errors.Is(err, delivery.ErrUpload):
		return "attachment_recovery"

	}
	if code := orpheus.Code(err); code != "" {
		_, _, safe := submissionResult(code)
		if safe != code {
			return "orpheus_error"
		}
		return "orpheus_" + safe
	}

	if e, ok := errors.AsType[*mattermost.HTTPError](err); ok {
		return fmt.Sprintf("mattermost_http_%d", e.Status)
	}
	return fmt.Sprintf("%T", err)
}

func (r *Runtime) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if r.Logger == nil {
		r.Logger = slog.Default()
	}
	if r.Engine.SourceID == "" {
		if err := r.Engine.Validate(ctx); err != nil {
			return err
		}
	}
	r.cfg = r.Engine.Config
	if err := r.indexHistory(ctx); err != nil {
		return err
	}
	r.Engine.setCorporateConfig(r.cfg)
	r.wake = make(chan struct{}, 1)
	r.jobs = map[conversation.Key]*scheduled{}
	r.channels = map[string]mattermost.Channel{}
	r.active = map[conversation.Key]int{}
	r.unknown = map[conversation.Key]bool{}
	r.watchers = map[string]context.CancelFunc{}
	r.watchKeys = map[string]conversation.Key{}
	r.retired = map[string]config.Workflow{}
	r.digests = map[conversation.Key]string{}
	r.scanned = map[string]time.Time{}
	r.discovered = map[string]time.Time{}
	r.Engine.Notify = func(key conversation.Key) {
		if ctx.Err() == nil {
			r.hint(key)
		}
	}
	r.Engine.Reserve = r.reserve
	var wg sync.WaitGroup
	wg.Go(func() { r.typingLoop(ctx) })
	defer func() { cancel(); wg.Wait(); r.ready.Store(false) }()
	wg.Go(func() {
		for ctx.Err() == nil {
			_ = r.Engine.MM.Watch(ctx, r.event)
			if ctx.Err() != nil {
				return
			}
			r.reconnects.Add(1)
			r.event(mattermost.Event{})
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
		}
	})
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	r.notify()
	for {
		select {
		case <-ctx.Done():
			return nil
		case cfg, ok := <-r.Reload:
			if !ok {
				r.Reload = nil
				continue
			}
			r.mu.Lock()
			if !reloadCompatible(r.cfg, cfg) {
				r.Logger.Error("configuration reload rejected", "reason", "process settings require restart")
			} else {
				for _, old := range r.cfg.StateWorkflows() {
					r.retired[statePartition(old)] = old
				}
				for _, w := range cfg.StateWorkflows() {
					delete(r.retired, statePartition(w))
				}
				r.Engine.limitPosts(&cfg)
				r.cfg = cfg
				r.Engine.setCorporateConfig(cfg)
				r.epoch++
				r.scanAt = time.Time{}
				r.scanned = map[string]time.Time{}
				r.discovered = map[string]time.Time{}
				r.digests = map[conversation.Key]string{}
				for _, j := range r.jobs {
					j.Retry = retry{}
					j.Dirty = true
					if j.Cancel != nil {
						j.Cancel()
					}
				}
			}
			r.mu.Unlock()
		case <-r.wake:
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return nil
		}
		r.mu.Lock()
		if !r.scanning && !time.Now().Before(r.scanAt) {
			r.scanning = true
			r.discovering = true
			cfg, epoch := r.cfg, r.epoch
			retired := make([]config.Workflow, 0, len(r.retired))
			for _, w := range r.retired {
				retired = append(retired, w)
			}
			wg.Go(func() { r.scan(ctx, cfg, retired, epoch) })
		}
		// Ordered dispatch prevents a noisy thread from monopolizing the worker pool.
		keys := make([]conversation.Key, 0, len(r.jobs))
		for key, j := range r.jobs {
			poll := !j.Retry.Permanent || r.active[key] > 0
			// A delivery retry can wait while a newly rediscovered session
			// is observed for capacity. Failed observations keep their own backoff.
			mayObserve := r.unknown[key] && !j.Retry.SnapshotFailed
			if !j.Working && (mayObserve || !time.Now().Before(j.Retry.At) && (j.Dirty || poll && !time.Now().Before(j.Next))) {
				keys = append(keys, key)
			}
		}
		slices.SortFunc(keys, func(a, b conversation.Key) int {
			if r.jobs[a].Order < r.jobs[b].Order {
				return -1
			}
			return 1
		})
		for _, key := range keys {
			if r.running >= r.cfg.MaxParallelThreads {
				break
			}
			j := r.jobs[key]
			j.Working = true
			j.Dirty = false
			j.CapacityWait = false
			r.running++
			ch, member := r.channels[key.Channel]
			owner, _ := r.cfg.Route(ch.ID, ch.Type)
			if owner != nil {
				routed := key
				routed.Workflow = owner.ID
				_, selected := r.historical(routed, *owner)
				owner = &selected
			}
			inScope := member && owner != nil && owner.ID == key.Workflow
			w := j.Workflow
			if inScope {
				w = *owner
				j.Workflow = w
			}
			if j.Retry.Failures > 0 {
				r.retries.Add(1)
			}
			jobCtx, cancel := context.WithCancel(ctx)
			j.Cancel = cancel
			wg.Go(func() { defer cancel(); r.work(jobCtx, ctx, &wg, key, w, ch, inScope) })
		}
		r.mu.Unlock()
	}
}

func (r *Runtime) reserve(key conversation.Key, w config.Workflow) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Complete discovery first, so unobserved sessions cannot evade the run limit.
	blocked := !r.initialized || r.discovering
	count := 0
	for k, n := range r.active {
		if k.Workflow == w.ID || r.cfg.StateCapacityKey(k.Workflow, k.Channel) == w.CapacityKey() {
			count += n
		}
	}
	for k := range r.unknown {
		if k.Workflow == w.ID || r.cfg.StateCapacityKey(k.Workflow, k.Channel) == w.CapacityKey() {
			blocked = true
		}
	}
	if blocked || count >= w.MaxConcurrentRuns {
		if j := r.jobs[key]; j != nil {
			j.CapacityWait = true
		}
		return false
	}
	r.active[key] = 1 // Hold capacity even when the admission response is lost.
	return true
}

func (r *Runtime) work(ctx, watchCtx context.Context, wg *sync.WaitGroup, key conversation.Key, w config.Workflow, ch mattermost.Channel, inScope bool) {
	started := time.Now()
	r.mu.Lock()
	j0 := r.jobs[key]
	trace := r.Engine.trace(key, j0.traceIDs...)
	j0.traceIDs = nil
	deleted, pending := j0.deletedIDs, j0.cancellation
	j0.deletedIDs = nil
	prior := j0.Retry
	observeOnly := r.unknown[key] && !prior.SnapshotFailed && time.Now().Before(prior.At)
	r.mu.Unlock()
	snapshot, err := r.Engine.API.Snapshot(ctx, key)
	snapshotFailed := err != nil
	if snapshotFailed {
		trace.log("queue", "failed", "snapshot_failed")
	}
	if err == nil {
		r.observe(watchCtx, wg, key, snapshot)
		if pending != nil && pending.observe(trace, snapshot) {
			pending = nil
		}
		if !prior.Permanent && !observeOnly {
			if len(trace.ids) > 0 || len(deleted) > 0 {
				known, _ := snapshot.Known()
				trace.ids = slices.DeleteFunc(trace.ids, func(id string) bool { return known[id] })
				deleted = slices.DeleteFunc(deleted, func(id string) bool { return !known[id] || pending != nil && slices.Contains(pending.ids, id) })
				if len(deleted) > 0 {
					trace.deleted = &deletionTrace{ids: deleted}
				}
			}
			err = r.Engine.reconcile(trace.bind(ctx), w, key, ch, inScope, snapshot)
			if d := trace.deleted; d != nil && d.readFailed {
				trace.ids = append(trace.ids, d.ids...)
				if d.cancel != nil {
					if pending != nil && pending.session == d.cancel.session && pending.run == d.cancel.run {
						d.cancel.ids = append(d.cancel.ids, pending.ids...)
					}
					pending = d.cancel
				}
			}
		}
	}
	r.cycleNanos.Add(int64(time.Since(started)))
	r.cycles.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[key]
	j.cancellation = pending
	if snapshotFailed || observeOnly {
		for _, id := range deleted {
			if !slices.Contains(j.deletedIDs, id) {
				j.deletedIDs = append(j.deletedIDs, id)
			}
		}
	}
	j.Working = false
	j.Cancel = nil
	r.running--
	r.sequence++
	j.Order = r.sequence
	j.Next = time.Now().Add(w.PollInterval.Value())
	_, waiting := errors.AsType[waitingAudience](err)
	_, unsubmitted := errors.AsType[unsubmittedInput](err)
	if waiting || unsubmitted {
		// Reconcile failed before any submission. Never release an uncertain run.
		delete(r.active, key)
		r.updateActiveRuns()
		r.wakeCapacityWaiters()
	}
	reviewPending := errors.Is(err, errReviewPending)
	switch {
	case reviewPending && (j.Dirty || r.active[key] > 0):
		// Keep watching the saved answer, without delaying another request
		// or releasing its reservation. Idle reviews retain their backoff.
		j.Retry = retry{Permanent: j.Retry.Permanent}
	case err != nil && ctx.Err() == nil:
		r.failures.Add(1)
		r.Logger.Error("thread reconciliation failed", "workflow", key.Workflow, "channel", key.Channel, "root", key.Root, "class", errorClass(err))
		j.Retry.Failures++
		j.Retry.SnapshotFailed = snapshotFailed
		j.Retry.AudienceWait = waiting || reviewPending
		j.Retry.InputWait = unsubmitted && r.Engine.waitingInput(key) != ""
		delay := min(5*time.Minute, time.Second*time.Duration(1<<min(j.Retry.Failures, 8)))
		delay += time.Duration(rand.Int64N(int64(delay/2) + 1))
		if mm, ok := errors.AsType[*mattermost.HTTPError](err); ok {
			delay = max(delay, mm.RetryAfter)
			j.Retry.AudienceWait = waiting && mm.Status != 429 && mm.RetryAfter == 0
			j.Retry.Permanent = j.Retry.Permanent || !waiting && (mm.Status == 400 || mm.Status == 404 || mm.Status == 413)
		}
		if errors.Is(err, delivery.ErrConflict) || orpheus.Code(err) == "idempotency_conflict" {
			j.Retry.Permanent = true
		}
		if j.Retry.Permanent {
			trace.log("queue", "failed", "thread_suspended")
		} else {
			trace.log("queue", "waiting", "reconcile_retry")
		}
		if next := time.Now().Add(delay); next.After(j.Retry.At) {
			j.Retry.At = next
		}
		j.Dirty = true
	case err == nil && observeOnly:
		j.Dirty = true // Preserve the pending reconciliation and its original retry time.
	case err == nil:
		j.Retry = retry{Permanent: j.Retry.Permanent}
		r.lastSuccess.Store(time.Now().Unix())
		r.Engine.mu.Lock()
		pending := r.Engine.inputQueue[key].count > 0
		_, frozen := r.Engine.pending[key]
		r.Engine.mu.Unlock()
		if !j.Retry.Permanent && !j.Dirty && !pending && !frozen && r.active[key] == 0 {
			delete(r.jobs, key)
		}
	}
	r.notify()
}

// Called with r.mu held.
func (r *Runtime) wakeCapacityWaiters() {
	for _, j := range r.jobs {
		if j.CapacityWait {
			j.Dirty = true
		}
	}
}

func (r *Runtime) observe(ctx context.Context, wg *sync.WaitGroup, key conversation.Key, snapshot conversation.Snapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	wasUnknown := r.unknown[key]
	delete(r.unknown, key)
	old := r.active[key]
	delete(r.active, key)
	watching := map[string]bool{}
	for _, s := range snapshot.Sessions {
		for _, run := range s.Runs {
			if !run.Terminal() {
				r.active[key]++
				watching[s.ID] = true
			}
		}
	}
	for sid := range watching {
		if _, ok := r.watchers[sid]; ok {
			continue
		}
		watchCtx, cancel := context.WithCancel(ctx)
		r.watchers[sid] = cancel
		r.watchKeys[sid] = key
		wg.Go(func() {
			for watchCtx.Err() == nil {
				_ = r.Engine.API.Watch(watchCtx, sid, func() { r.hint(key) })
				if watchCtx.Err() != nil {
					return
				}
				r.reconnects.Add(1)
				select {
				case <-watchCtx.Done():
					return
				case <-time.After(3 * time.Second):
				}
			}
		})
	}
	for sid, k := range r.watchKeys {
		if k == key && !watching[sid] {
			r.watchers[sid]()
			delete(r.watchers, sid)
			delete(r.watchKeys, sid)
		}
	}
	if old > r.active[key] || wasUnknown && len(r.unknown) == 0 {
		r.wakeCapacityWaiters()
	}
	r.updateActiveRuns()
}

// Called with r.mu held, including when another thread observed a reservation.
func (r *Runtime) updateActiveRuns() {
	total := 0
	for _, n := range r.active {
		total += n
	}
	r.activeRuns.Store(int64(total))
}

// A single discovery goroutine runs independently of thread workers. Its bounded
// queue can apply backpressure without blocking unrelated thread notifications.
func (r *Runtime) discoveredJob(ctx context.Context, epoch uint64, key conversation.Key, w config.Workflow, unknown bool, ids ...string) bool {
	for ctx.Err() == nil {
		r.mu.Lock()
		if epoch != r.epoch {
			r.mu.Unlock()
			return false
		}
		ok := r.enqueue(key, w)
		if ok {
			for _, id := range ids {
				r.jobs[key].note(id)
			}
		}
		if ok && unknown {
			r.unknown[key] = true
		}
		r.mu.Unlock()
		r.notify()
		if ok {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return false
}
func (r *Runtime) scan(ctx context.Context, cfg config.Config, retired []config.Workflow, epoch uint64) {
	success := false
	defer func() {
		r.mu.Lock()
		r.scanning = false
		r.discovering = false
		if epoch == r.epoch {
			r.initialized = success
			interval := 30 * time.Second
			for _, w := range cfg.Workflows {
				interval = min(interval, w.PollInterval.Value())
			}
			if !success {
				interval = 3 * time.Second
			}
			r.scanAt = time.Now().Add(interval)
			r.ready.Store(success)
			for _, j := range r.jobs {
				if j.CapacityWait {
					j.Dirty = true
				}
			}
		}
		r.mu.Unlock()
		r.notify()
	}()
	channels, err := r.Engine.MM.Channels(ctx)
	if err != nil {
		r.Logger.Error("channel discovery failed", "class", errorClass(err))
		return
	}
	channels, err = r.leaveUnroutedPrivateChannels(ctx, cfg, channels, epoch)
	if err != nil {
		return
	}
	channelMap := map[string]mattermost.Channel{}
	for _, ch := range channels {
		if ch.DeleteAt == 0 {
			channelMap[ch.ID] = ch
		}
	}
	r.mu.Lock()
	if epoch != r.epoch {
		r.mu.Unlock()
		return
	}
	for key, j := range r.jobs {
		old, had := r.channels[key.Channel]
		current, has := channelMap[key.Channel]
		if had != has || old.Type != current.Type {
			j.Dirty = true
			if j.Cancel != nil {
				j.Cancel()
			}
		}
	}
	for id := range r.skipped {
		if _, ok := channelMap[id]; !ok {
			delete(r.skipped, id)
		}
	}
	r.channels = channelMap
	r.mu.Unlock()
	// Register existing sessions before admitting new runs.
	workflows := append(cfg.StateWorkflows(), retired...)
	for _, w := range cfg.StateWorkflows() {
		for _, id := range w.HistoryNamespaces {
			old := w
			old.ID = id
			workflows = append(workflows, old)
		}
	}
	for _, w := range workflows {
		r.mu.Lock()
		due := time.Since(r.discovered[statePartition(w)]) >= w.FullReconcileInterval.Value()
		r.mu.Unlock()
		if !due {
			continue
		}
		sessions, err := r.Engine.API.Sessions(ctx, "mattermost/"+w.ID, "")
		if err != nil {
			r.Logger.Error("session discovery failed", "class", errorClass(err))
			return
		}
		for _, session := range sessions {
			if !strings.HasPrefix(session.ExternalKey, r.Engine.SourceID+":channel:") {
				continue
			}
			key, err := conversation.ParseKey(r.Engine.SourceID, w.ID, session.ExternalKey)
			if err != nil {
				r.Logger.Error("session identity invalid")
				return
			}
			// One old namespace can contain other channels; never attach them to
			// the current channel's role or authority during migration.
			if len(w.IncludeIDs) > 0 && !slices.Contains(w.IncludeIDs, key.Channel) || slices.Contains(w.ExcludeIDs, key.Channel) {
				continue
			}
			if slices.Contains(w.HistoryNamespaces, w.ID) {
				ch := channelMap[key.Channel]
				current, routeErr := cfg.Route(key.Channel, ch.Type)
				if routeErr != nil || current == nil {
					continue
				}
				currentKey := key
				currentKey.Workflow = current.ID
				target, selected := r.historical(currentKey, *current)
				if target != key {
					continue
				}
				if !r.discoveredJob(ctx, epoch, key, selected, true) {
					return
				}
				continue
			}
			if !r.discoveredJob(ctx, epoch, key, w, true) {
				return
			}
		}
		r.mu.Lock()
		if epoch == r.epoch {
			r.discovered[statePartition(w)] = time.Now()
		}
		r.mu.Unlock()
	}
	r.mu.Lock()
	if epoch != r.epoch {
		r.mu.Unlock()
		return
	}
	r.discovering = false
	r.initialized = true
	for _, j := range r.jobs {
		if j.CapacityWait {
			j.Dirty = true
		}
	}
	r.mu.Unlock()
	r.notify()
	for _, ch := range channels {
		if ch.DeleteAt != 0 {
			continue
		}
		w, err := cfg.Route(ch.ID, ch.Type)
		if err != nil {
			return
		}
		if w == nil || w.Draining {
			continue
		}
		r.mu.Lock()
		due := time.Since(r.scanned[ch.ID]) >= w.PollInterval.Value()
		r.mu.Unlock()
		if !due {
			continue
		}
		posts, err := r.Engine.MM.Posts(ctx, ch.ID, w.AdmissionFrom())
		if err != nil {
			r.Logger.Error("channel replay failed", "channel", ch.ID, "class", errorClass(err))
			return
		}
		versions := map[string][]conversation.Version{}
		triggers := map[string][]string{}
		for _, p := range posts {
			versions[p.Root()] = append(versions[p.Root()], conversation.PostVersion(p))
			reason := candidateSkip(p, ch, *w, r.Engine.Bot, cfg.AutoContinueFrom)
			if reason == "" {
				triggers[p.Root()] = append(triggers[p.Root()], p.ID)
			} else if r.Engine.logger != nil && p.UserID != r.Engine.Bot.ID && reason != "before_cutover" {
				key := conversation.Key{Source: r.Engine.SourceID, Workflow: w.ID, Channel: ch.ID, Root: p.Root()}
				r.mu.Lock()
				key, _ = r.historical(key, *w)
				// Passive posts in an active thread can still be considered by its worker.
				if r.epoch == epoch && r.jobs[key] == nil && r.active[key] == 0 {
					r.traceSkip(p, "replay", reason)
				}
				r.mu.Unlock()
			}
		}
		for root, v := range versions {
			key := conversation.Key{Source: r.Engine.SourceID, Workflow: w.ID, Channel: ch.ID, Root: root}
			key, selected := r.historical(key, *w)
			digest := attachments.ObjectHash(v)
			r.mu.Lock()
			changed := r.digests[key] != digest
			relevant := len(triggers[root]) > 0 || r.active[key] > 0 || r.jobs[key] != nil
			r.mu.Unlock()
			if !changed || !relevant {
				continue
			}
			r.Engine.trace(key, triggers[root]...).log("received", "seen", "replay")
			if !r.discoveredJob(ctx, epoch, key, selected, false, triggers[root]...) {
				return
			}
			r.mu.Lock()
			if epoch == r.epoch {
				r.digests[key] = digest
			}
			r.mu.Unlock()
		}
		r.mu.Lock()
		if epoch == r.epoch {
			r.scanned[ch.ID] = time.Now()
		}
		r.mu.Unlock()
	}
	r.mu.Lock()
	var lag time.Duration
	for ch, when := range r.scanned {
		if _, ok := channelMap[ch]; ok {
			lag = max(lag, time.Since(when))
		}
	}
	r.replayLag.Store(int64(lag))
	r.mu.Unlock()
	success = true
}

func (r *Runtime) leaveUnroutedPrivateChannels(ctx context.Context, cfg config.Config, channels []mattermost.Channel, epoch uint64) ([]mattermost.Channel, error) {
	kept := make([]mattermost.Channel, 0, len(channels))
	var failures []error
	for i, ch := range channels {
		if ch.DeleteAt != 0 || ch.Type != "P" {
			kept = append(kept, ch)
			continue
		}
		workflow, err := cfg.Route(ch.ID, ch.Type)
		if err != nil {
			r.Logger.Error("private channel routing failed", "channel", ch.ID)
			failures = append(failures, err)
			kept = append(kept, ch)
			continue
		}
		if workflow != nil {
			kept = append(kept, ch)
			continue
		}
		if cfg.KeepUnroutedPrivateMemberships {
			// Keep the membership but omit the channel from reconciliation.
			continue
		}
		// Serialize this irreversible membership change with configuration reloads.
		r.mu.Lock()
		if epoch != r.epoch {
			r.mu.Unlock()
			return append(kept, channels[i:]...), errors.Join(failures...)
		}
		err = r.Engine.MM.RemoveChannelMember(ctx, ch.ID, r.Engine.Bot.ID)
		r.mu.Unlock()
		if err != nil && mattermost.Status(err) != http.StatusNotFound {
			r.Logger.Error("private channel removal failed", "channel", ch.ID, "class", errorClass(err))
			failures = append(failures, err)
			kept = append(kept, ch)
			continue
		}
		r.Logger.Info("left private channel without workflow", "channel", ch.ID)
	}
	return kept, errors.Join(failures...)
}
