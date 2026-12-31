package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

// Keep diagnostics outside the durable conversation. Never pass posts, receipt
// blobs, service responses, workflow names or error strings to the logger.
type messageTrace struct {
	deleted                 *deletionTrace
	logger                  *slog.Logger
	bot, chat, root, run    string
	ids                     []string
	answerPart, answerParts int
	journalUnconfirmed      bool
}

// Accepted posts stay excluded from ordinary replay. Only a fresh deletion
// may associate a failed thread read with the original input.
type deletionTrace struct {
	ids        []string
	readFailed bool
	cancel     *cancelTrace
}
type cancelTrace struct {
	session, run string
	ids          []string
}

// A failed root read can affect a different run in the same thread. Attribute
// cancellation only to inputs that actually belong to the active run.
func (e *Engine) traceCancel(d *deletionTrace, key conversation.Key, s conversation.Session, r conversation.Run) messageTrace {
	if d == nil || s.ID == "" || r.ID == "" || r.SessionID != s.ID {
		return messageTrace{}
	}
	env, err := contract(s, r)
	if err != nil || env.Key() != key {
		return messageTrace{}
	}
	inputs := e.outputTrace(env, s, r.ID)
	ids := slices.DeleteFunc(slices.Clone(d.ids), func(id string) bool { return !slices.Contains(inputs.ids, id) })
	if len(ids) == 0 {
		return messageTrace{}
	}
	d.cancel = &cancelTrace{session: s.ID, run: r.ID, ids: ids}
	return e.trace(key, ids...)
}

// Successful Cancel can still mean cancelling. Only an observed terminal
// snapshot for this exact run confirms the outcome, even on a suspended job.
func (c *cancelTrace) observe(t messageTrace, snapshot conversation.Snapshot) bool {
	for _, s := range snapshot.Sessions {
		if s.ID != c.session {
			continue
		}
		for _, r := range s.Runs {
			if r.ID == c.run && r.Terminal() {
				t.ids = c.ids
				if r.Status == "cancelled" {
					t.log("run", "seen", "cancel_confirmed")
				} else {
					t.log("run", "seen", "finished_without_cancel")
				}
				return true
			}
		}
	}
	return false
}

func (e *Engine) trace(key conversation.Key, ids ...string) messageTrace {
	return messageTrace{logger: e.logger, bot: e.Bot.ID, chat: key.Channel, root: key.Root, ids: ids}
}

func (t messageTrace) log(stage, result, reason string) {
	t.record(stage, result, reason, "")
}

// Keep the existing event and add only a fixed code to this copy of the trace.
// An unexpected profile cannot establish anything about the requested member.
func (t messageTrace) memberUnconfirmed(idMismatch, deleted, expectBot bool) {
	if t.logger == nil {
		return
	}
	var issue string
	switch {
	case idMismatch:
		issue = "id_mismatch"
	case deleted:
		issue = "deleted"
	case expectBot:
		issue = "expected_bot_got_human"
	default:
		issue = "expected_human_got_bot"
	}
	t.logger = t.logger.With("member_issue", issue)
	t.log("route", "failed", "member_unconfirmed")
}

func (t messageTrace) record(stage, result, reason, reply string) {
	if t.logger == nil || !config.ValidID(t.bot) || !config.ValidID(t.chat) || !config.ValidID(t.root) {
		return
	}
	attrs := []slog.Attr{
		slog.String("transport", "mattermost"), slog.String("bot_id", t.bot),
		slog.String("chat_id", t.chat), slog.String("root_id", t.root),
		slog.String("stage", stage), slog.String("result", result), slog.String("reason", reason),
	}
	if config.ValidID(reply) {
		attrs = append(attrs, slog.String("reply_id", reply))
	}
	if t.answerParts > 1 {
		attrs = append(attrs, slog.String("answer_part", strconv.Itoa(t.answerPart)), slog.String("answer_parts", strconv.Itoa(t.answerParts)))
		if t.journalUnconfirmed {
			attrs = append(attrs, slog.String("journal", "unconfirmed"))
		}
	}
	if id, err := uuid.Parse(t.run); err == nil && id.String() == t.run && id != uuid.Nil {
		attrs = append(attrs, slog.String("run_id", t.run))
	}
	for _, id := range t.ids {
		if config.ValidID(id) {
			t.logger.LogAttrs(context.Background(), slog.LevelInfo, "message_trace", append(attrs, slog.String("message_id", id))...)
		}
	}
}

type messageTraceKey struct{}

func (t messageTrace) bind(ctx context.Context) context.Context {
	return context.WithValue(ctx, messageTraceKey{}, t)
}
func traceFrom(ctx context.Context) messageTrace {
	t, _ := ctx.Value(messageTraceKey{}).(messageTrace)
	return t
}

// Only the authenticated directory's explicit negative decision means denial.
// Network, authentication and malformed responses cannot establish user rights.
func (t messageTrace) providerFailure(status int) {
	reason := "provider_unavailable"
	switch status {
	case http.StatusOK:
		reason = "provider_invalid_response"
	case http.StatusUnauthorized, http.StatusForbidden:
		reason = "provider_request_rejected"
	case http.StatusTooManyRequests:
		reason = "provider_busy"
	}
	t.log("provider", "failed", reason)
}

func submissionResult(code string) (string, string, string) {
	switch code {
	case "service_access_denied", "input_subject_denied":
		return "run", "denied", code
	case "service_credentials_conflict", "invocation_already_accepted", "access_context_required", "invalid_service_scope", "request_too_large", "environment_too_large", "validation_error", "unknown_profile", "incompatible_model_profile", "unknown_template", "unknown_service":
		return "run", "failed", code
	case "service_scope_changed", "run_not_accepting_messages", "capacity_exceeded":
		return "queue", "waiting", code
	default:
		return "run", "uncertain", "submission_unconfirmed"
	}
}

// A verified historical notice is not a new delivery. Recheck the binding
// on every observation, even after this process has logged the receipt.
func (e *Engine) verifyCancellation(w config.Workflow, key conversation.Key, env conversation.Envelope, initial conversation.Message, run, reply string) error {
	id, err := uuid.Parse(run)
	if err != nil || id == uuid.Nil || id.String() != run || !config.ValidID(env.Anchor) || reply == env.Anchor || initial.ExternalKey != key.MessageKey(env.Anchor) {
		return delivery.ErrUnconfirmed
	}
	if _, err := e.signedThreadInput(w, key, env); err != nil {
		return delivery.ErrUnconfirmed
	}
	if previous, seen := e.verifiedCancellations.LoadOrStore(run, reply); seen {
		if previous != reply {
			return delivery.ErrConflict
		}
		return nil
	}
	trace := e.trace(key, env.Anchor)
	trace.run = run
	trace.record("delivery", "verified", "cancellation_receipt_verified", reply)
	return nil
}

// A run can contain multiple accepted user batches. A quoted or deferred post
// is context only and must never be reported as having started this run.
func (e *Engine) outputTrace(env conversation.Envelope, s conversation.Session, run string) messageTrace {
	t := e.trace(env.Key(), env.TriggerIDs...)
	t.run = run
	if t.logger == nil {
		return t
	}
	t.ids = slices.Clone(t.ids)
	for _, m := range s.Messages {
		if m.RunID != run || m.Role != "user" || m.Delivery != "delivered" || !conversation.HasMetadata(m.Metadata) {
			continue
		}
		input, err := conversation.Decode(m.Metadata)
		if err == nil && input.Kind == "clarification" && input.Key() == env.Key() {
			t.ids = append(t.ids, input.TriggerIDs...)
		}
	}
	return t
}

func (t messageTrace) finished(r conversation.Run) {
	switch r.Status {
	case "completed":
		t.log("run", "completed", "run_completed")
	case "cancelled":
		t.log("run", "cancelled", "run_cancelled")
	case "failed":
		reason := "run_failed"
		if r.StopReason == "run_timeout" {
			reason = "run_timeout"
		}
		for _, hook := range r.Hooks {
			if hook.Status == "failed" {
				if hook.Name == "before_run" {
					reason = "input_hook_failed"
				}
				if hook.Name == "after_run" {
					reason = "output_hook_failed"
				}
			}
		}
		t.log("run", "failed", reason)
	}
}

// A historical report may be visited repeatedly without a publication.
// Only observe a terminal state alongside a new report publication attempt.
func (t messageTrace) observeReport(run conversation.Run) func(delivery.Receipt, string, bool, error) {
	finished := sync.OnceFunc(func() { t.finished(run) })
	return func(r delivery.Receipt, reply string, attempted bool, err error) {
		finished()
		t.observe(r, reply, attempted, err)
	}
}

func deliveryKind(r delivery.Receipt) string {
	switch r.MessageID {
	case "input_unmapped", "output_access_notice":
		return "access_notice"
	case "input_rejected":
		return "input_rejected"
	case "run_status":
		return "run_notice"
	case "empty_result":
		return "empty_result"
	case "attachments_failed":
		return "attachment_notice"
	case "attachments_only":
		return "attachments"
	case "feedback_started":
		return "progress"
	}
	switch {
	case strings.HasPrefix(r.MessageID, "attachment_repair:"):
		return "attachment_repair"
	case strings.HasPrefix(r.MessageID, "report-stop:"):
		return "run_notice"
	case r.ReportJob != "" && r.ReportPosition > 0:
		return "progress"
	case r.ReportJob != "":
		return "report"
	case r.Temporary:
		return "progress"
	default:
		return "answer"
	}
}

func (t messageTrace) delivered(kind, reply string, attempted bool, err error) {
	switch {
	case err == nil && config.ValidID(reply):
		t.record("delivery", "sent", kind, reply)
	case errors.Is(err, delivery.ErrUnconfirmed):
		t.log("delivery", "uncertain", "send_unconfirmed")
	case errors.Is(err, delivery.ErrRejected):
		t.log("delivery", "failed", "send_rejected")
	case errors.Is(err, delivery.ErrBinding):
		t.log("delivery", "denied", "output_binding_invalid")
	case errors.Is(err, errWithholdOutput):
		t.log("delivery", "denied", "audience_changed")
	case errors.Is(err, delivery.ErrUpload):
		t.record("delivery", "failed", "attachment_missing", reply)
	case errors.Is(err, delivery.ErrConflict):
		t.log("delivery", "failed", "receipt_conflict")
	case !attempted:
		t.log("delivery", "failed", "pre_send_check")
	case mattermost.Status(err) >= 400 && mattermost.Status(err) < 500:
		t.log("delivery", "failed", "send_rejected")
	default:
		t.log("delivery", "uncertain", "send_unconfirmed")
	}
}

// A later receipt can confirm a previously uncertain part. Report the same
// one-based position for both events without changing the stored receipt.
func (t messageTrace) observe(r delivery.Receipt, reply string, attempted bool, err error) {
	kind := deliveryKind(r)
	if kind == "answer" && r.Parts > 1 && r.Part >= 0 && r.Part < r.Parts {
		t.answerPart, t.answerParts = r.Part+1, r.Parts
		if errors.Is(err, delivery.ErrUnconfirmed) && config.ValidID(reply) {
			t.journalUnconfirmed = true
			t.record("delivery", "sent", kind, reply)
			return
		}
	}
	t.delivered(kind, reply, attempted, err)
}

// traceSkip runs under Runtime.mu. Both the live feed and periodic scans see
// the same posts. Keep only the ID and last edit timestamp per channel, never
// content or its digest. These observations must not change scheduling.
func (r *Runtime) traceSkip(p mattermost.Post, source, reason string) {
	if r.Engine.logger == nil {
		return
	}
	if r.skipped == nil {
		r.skipped = map[string]map[string]int64{}
	}
	seen := r.skipped[p.ChannelID]
	if seen == nil {
		seen = map[string]int64{}
		r.skipped[p.ChannelID] = seen
	}
	version := max(p.CreateAt, p.EditAt, p.DeleteAt)
	if earlier, ok := seen[p.ID]; ok && earlier >= version {
		return
	}
	seen[p.ID] = version
	trace := r.Engine.trace(conversation.Key{Channel: p.ChannelID, Root: p.Root()}, p.ID)
	trace.log("received", "seen", source)
	trace.log("route", "skipped", reason)
}
