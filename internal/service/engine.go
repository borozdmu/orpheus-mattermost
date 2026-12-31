// Package service reconciles source threads with authoritative Orpheus history.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/orpheus-agents/orpheus-mattermost/internal/feedback"

	"github.com/orpheus-agents/orpheus-mattermost/internal/agentbox"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/transcription"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
	"github.com/orpheus-agents/orpheus/client/modelcommand"
)

type API interface {
	Snapshot(context.Context, conversation.Key) (conversation.Snapshot, error)
	Sessions(context.Context, string, string) ([]conversation.Session, error)
	Submit(context.Context, config.Workflow, conversation.Envelope, []conversation.InputMessage, string, string, string) (conversation.Accepted, error)
	Cancel(context.Context, string, string) error
	Run(context.Context, string, string) (conversation.Run, error)
	Watch(context.Context, string, func()) error
}
type MM interface {
	AccessRefusals(context.Context, string, string) (map[string]bool, error)
	SaveAccessRefusal(context.Context, string, string, []string) error
	conversation.ContextSource
	delivery.Source
	Channels(context.Context) ([]mattermost.Channel, error)
	RemoveChannelMember(context.Context, string, string) error
	Posts(context.Context, string, time.Time) ([]mattermost.Post, error)
	Me(context.Context) (mattermost.User, error)
	Audience(context.Context, string) ([]string, error)
	MaxPostChars(context.Context) (int, error)
	Typing(context.Context, string, string) error
	Watch(context.Context, func(mattermost.Event)) error
}

// Sandbox access is limited to preparing a clarification for an active run.
type Sandbox interface {
	Prepare(context.Context, conversation.Session, conversation.Run, config.Workflow, attachments.Request) error
}

type pending struct {
	toolAttempted     bool
	declinedRun       bool
	refusalExpires    time.Time
	priorThreadInput  bool
	accessRetryUntil  time.Time
	accessRefused     bool
	terminalRejection string
	reportParent      *acceptedReport
	VoicePrepared     bool

	Channel                   mattermost.Channel
	TriggerPosts              []mattermost.Post
	Workflow                  config.Workflow
	Envelope                  conversation.Envelope
	Session, Run, Predecessor string
	Messages                  []conversation.InputMessage
}
type VoiceTranscriber interface {
	Transcribe(context.Context, []byte) (string, error)
}

type queuedInput struct {
	count        int
	inputVersion string // scheduling only, never evidence of admission
}

type Engine struct {
	heldPost      string         // immutable, never a post version or a grant
	checkedInputs []checkedInput // immutable after closed startup
	initialFiles  sync.Map       // original authorized bodies for the checked posts
	released      bool           // only the approved transition uses original receipts

	pendingOutputRefusals sync.Map // unacknowledged by both Core and the bot until read back

	verifiedCancellations sync.Map // original run -> native post, once per receiver

	readerClaims     sync.Map
	logger           *slog.Logger
	submittingReport *pending
	currentReport    acceptedReport
	reportMu         sync.Mutex
	closedReport     uuid.UUID
	corporateMu      sync.RWMutex
	corporateConfig  *config.Config
	Voice            VoiceTranscriber
	Replies          *ReplyAuthority

	Config       config.Config
	MM           MM
	API          API
	Sandbox      Sandbox
	SourceID     string
	mu           sync.Mutex
	pending      map[conversation.Key]pending
	pendingSince map[conversation.Key]time.Time
	inputQueue   map[conversation.Key]queuedInput
	outputQueue  map[string]bool
	Notify       func(conversation.Key)
	Bot          mattermost.User
	Reserve      func(conversation.Key, config.Workflow) bool
	MaxPostChars int

	uncertainOriginalWrites map[string]bool
}

func (e *Engine) get(key conversation.Key) (pending, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.pending[key]
	return p, ok
}
func (e *Engine) set(key conversation.Key, p pending) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pending == nil {
		e.pending = map[conversation.Key]pending{}
	}
	if e.pendingSince == nil {
		e.pendingSince = map[conversation.Key]time.Time{}
	}
	if _, ok := e.pendingSince[key]; !ok {
		e.pendingSince[key] = time.Now()
	}
	e.pending[key] = p
}
func (e *Engine) clear(key conversation.Key) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.pending, key)
	delete(e.pendingSince, key)
	delete(e.inputQueue, key)
}

// Gauges describe the last reconciled admission batches and runs blocked on
// publication. They are observations, not an independent delivery ledger.
func (e *Engine) queues() (inputs, outputs int, uncertain time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// This hold outlives scans, visibility and admission of other messages.
	if e.heldPost != "" {
		inputs++
	}
	for _, q := range e.inputQueue {
		inputs += q.count
	}
	outputs = len(e.outputQueue)
	for _, since := range e.pendingSince {
		uncertain = max(uncertain, time.Since(since))
	}
	return
}
func (e *Engine) queued(key conversation.Key, count int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.inputQueue == nil {
		e.inputQueue = map[conversation.Key]queuedInput{}
	}
	if count == 0 {
		delete(e.inputQueue, key)
	} else {
		q := e.inputQueue[key]
		q.count = count
		e.inputQueue[key] = q
	}
}
func contract(s conversation.Session, r conversation.Run) (conversation.Envelope, error) {
	env, _, err := initialInput(s, r)
	return env, err
}
func initialInput(s conversation.Session, r conversation.Run) (conversation.Envelope, conversation.Message, error) {
	for _, m := range s.Messages {
		if m.RunID == r.ID && m.Role == "user" {
			if !conversation.HasMetadata(m.Metadata) {
				continue
			}
			env, err := conversation.Decode(m.Metadata)
			if err != nil {
				return env, m, err
			}
			if env.Kind == "initial" {
				return env, m, nil
			}
		}
	}
	return conversation.Envelope{}, conversation.Message{}, errors.New("run lacks initial input contract")
}
func hookOutput(s conversation.Session, r conversation.Run, env conversation.Envelope, bot string) (attachments.Output, error) {
	if r.AgentStatus == "" {
		return attachments.Output{Files: []attachments.Artifact{}}, nil
	}
	for _, h := range r.Hooks {
		if h.Name == "after_run" && h.Status == "completed" && h.Completeness == "complete" {
			var o attachments.Output
			if len(h.Output) > 16<<10 || json.Unmarshal([]byte(h.Output), &o) != nil {
				return o, errors.New("invalid hook manifest")
			}
			if o.Stage != "ready" {
				return o, errors.New("export incomplete")
			}
			return o, o.Validate(attachments.Export{SourceID: env.Source, BotID: bot, ChannelID: env.Channel, SessionID: s.ID, RunID: r.ID, Limits: env.Request.Limits})
		}
	}
	return attachments.Output{}, errors.New("export result unknown")
}
func (e *Engine) publish(ctx context.Context, p *delivery.Publisher, s conversation.Session, r conversation.Run, w config.Workflow) (result error) {
	env, initial, err := initialInput(s, r)
	if err == nil && env.Report != nil {
		return nil
	}
	// The retired receiver was drained through Since. Its terminal outputs
	// remain history even if somebody deleted the original post or receipt.
	if err == nil && w.ParticipantRouting && len(w.HistoryNamespaces) > 0 && r.Terminal() &&
		env.Key() == p.Key && !w.RetainsRevision(env.Revision) && env.WindowEnd < w.Since.UnixMilli() {
		return nil
	}
	defer func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.outputQueue == nil {
			e.outputQueue = map[string]bool{}
		}
		if result != nil {
			e.outputQueue[r.ID] = true
		} else {
			delete(e.outputQueue, r.ID)
			delete(e.uncertainOriginalWrites, r.ID)
		}
	}()
	if err != nil {
		return err
	}
	var refusal *outputRefusal
	// The old receiver drains before cutover. It did not persist attempts in
	// Core, so historical output (including a deleted receipt) must never be
	// reinterpreted as permission to claim, upload a file or send a notice.
	if w.ParticipantRouting && w.AgentID != "" {
		var task agentcontract.Assignment
		if env.AccessContext != nil && env.AccessContext.Assignment != nil {
			task, err = agentcontract.Decode(*env.AccessContext.Assignment)
			if err != nil {
				return delivery.ErrBinding
			}
		}
		if participantAnswer(task) {
			if w.Access == nil || task.Agent != w.AgentID || s.ID == "" || r.ID == "" || r.SessionID != s.ID {
				return delivery.ErrBinding
			}
			refusal = &outputRefusal{key: attachments.ObjectHash([]string{"participant-output-v1", e.Bot.ID, p.Key.Namespace(), p.Key.External(), s.ID, r.ID})}
			if delivery.AudienceRevoked(r.Deliveries) {
				e.pendingOutputRefusals.Delete(refusal.key)
				return nil // no upload, repair, alternate route or later fragment
			}
			if _, held := e.pendingOutputRefusals.Load(refusal.key); held {
				return errors.Join(delivery.ErrUnconfirmed, e.saveOutputRefusal(ctx, p.Key, refusal.key))
			}
		}
		if !task.UsesDeliveryJournal() {
			if r.Terminal() {
				return nil
			}
			return errors.New("undrained historical assignment")
		}
	}
	trace := e.outputTrace(env, s, r.ID)
	ctx = trace.bind(ctx)
	traceStatus := sync.OnceFunc(func() { trace.finished(r) })
	progressID := ""
	p.Observe = func(receipt delivery.Receipt, reply string, attempted bool, err error) {
		if attempted && reply == "" && env.LocalFilesOriginal && p.Journal == nil && len(receipt.Attachments) > 0 && uncertainOriginalWrite(err) {
			e.holdOriginalWrite(r.ID)
		}
		traceStatus()
		if progressID != "" && progressID == receipt.MessageID {
			trace.delivered("progress", reply, attempted, err)
			return
		}
		trace.observe(receipt, reply, attempted, err)
	}
	defer func() { p.Observe = nil }()
	if w.ParticipantRouting && w.AgentID != "" {
		journal, ok := e.API.(delivery.Journal)
		if !ok {
			return errors.New("delivery journal unavailable")
		}
		p.Journal, p.Attempts = journal, slices.Clone(r.Deliveries)
		defer func() { p.Journal = nil; p.Attempts = nil }()
	}
	if w.OrdinaryUse() && (env.Key() != p.Key || s.AllowMultipleRuns || env.LocalFiles || s.LocalFiles || len(r.Hooks) != 0) {
		return errors.New("ordinary output does not belong to the isolated text session")
	}
	if w.Access != nil {
		defer func() {
			if refusal != nil && refusal.observed {
				if delivery.AudienceRevoked(p.Attempts) {
					e.pendingOutputRefusals.Delete(refusal.key)
					if errors.Is(result, delivery.ErrRejected) {
						result = nil
					}
				} else if !refusal.saved {
					result = errors.Join(delivery.ErrUnconfirmed, e.saveOutputRefusal(ctx, p.Key, refusal.key))
				}
				return
			}
			if errors.Is(result, errReviewPending) {
				result = errReviewPending
				return
			}
			if errors.Is(result, errWithholdOutput) || errors.Is(result, delivery.ErrBinding) {
				result = nil
				return
			}
			if _, ok := errors.AsType[*audienceDenial](result); ok && env.AccessContext != nil {
				if p.CompleteNotice("output_access_notice", r.ID) {
					result = nil
					return
				}
				actor := env.AccessContext.Subject.ID
				authors, err := replyAuthors(w, env, p.Posts)
				if err != nil {
					result = err
					return
				}
				result = e.accessNotice(ctx, w, p, env, actor, authors, result, r.ID)
			}
		}()
		if refusal != nil {
			p.BeforeClaim = func(ctx context.Context) error {
				a, err := e.participantAssignment(w, p.Key, env)
				if err != nil || !participantAnswer(a) {
					return errors.Join(errReviewPending, delivery.ErrCheckUnavailable, delivery.ErrBinding)
				}
				if err := e.checkReplyChannel(ctx, p.Key, a); err != nil {
					return errors.Join(errReviewPending, delivery.ErrCheckUnavailable, err)
				}
				return nil
			}
			defer func() { p.BeforeClaim = nil; p.UploadPending = nil }()
		}
		p.BeforeCreate = func(ctx context.Context) error {
			if w.ParticipantRouting {
				err := e.checkParticipantOutput(ctx, w, p.Key, env, refusal)
				if err != nil && refusal != nil {
					if errors.Is(err, delivery.ErrAudienceRevoked) {
						refusal.observed = true
						return err
					}
					if mm, ok := errors.AsType[*mattermost.HTTPError](err); ok && (mm.Status == 429 || mm.RetryAfter > 0) {
						return errors.Join(delivery.ErrCheckUnavailable, err)
					}
					return errors.Join(errReviewPending, delivery.ErrCheckUnavailable, err)
				}
				if err != nil && r.Status == "completed" && reviewedQuestion(p.Key, env.Anchor) {
					if mm, ok := errors.AsType[*mattermost.HTTPError](err); ok && (mm.Status == 429 || mm.RetryAfter > 0) {
						return err
					}
					// Preserve the journal reason while holding only this result.
					return errors.Join(errReviewPending, err)
				}
				return err
			}
			if err := validateProtectedContext(env, w); err != nil {
				// A later workflow revision cannot authorize a missing post from a
				// retired projection. Leave its receipts intact and reconcile the
				// remaining runs and new input in this thread.
				if r.Terminal() && env.Revision != "" && env.Revision != w.EffectiveRevision && errors.Is(err, errProjectionChanged) {
					return errWithholdOutput
				}
				if w.Access.Peer != nil || len(w.Access.BotRecipients) > 0 || w.Access.LocalPolicy() {
					return err
				}
				return errWithholdOutput
			}
			audience, observed, err := e.confirmAudience(ctx, w, p.Key)
			if err != nil {
				return err
			}
			if _, _, err = projectAccess(*w.Access, audience, env.AccessContext.Subject.ID); err != nil {
				return err
			}
			if w.OrdinaryUse() && !slices.Equal(audience, env.AccessProof.AudienceSubjects) {
				return errWithholdOutput
			}
			for _, id := range audience {
				if !slices.Contains(env.AccessProof.AudienceSubjects, id) {
					return errWithholdOutput
				}
			}
			authors, err := replyAuthors(w, env, p.Posts)
			if err != nil {
				return err
			}
			if err = e.workflowGate(ctx, w, env, audience, authors); err != nil {
				return err
			}
			wasPublic := env.AccessProof.Audience != nil && env.AccessProof.Audience.Kind == "team-current"
			if w.AgentID != "" && (w.Access.ServiceRecipient != "" || len(w.Access.BotRecipients) > 0 && (w.PublicTeamAudience || wasPublic)) {
				return e.confirmBotOutput(ctx, env, p.Key, audience, observed, w.Access.ServiceRecipient != "")
			}
			return nil
		}
		defer func() { p.BeforeCreate = nil }()
	}
	p.SkipAttachments = p.NoticeExists("attachments_failed", r.ID)
	defer func() { p.SkipAttachments = false }()
	temporary := false
	frozenCost := ""
	export, localFiles := outputExport(w, env, s)
	original := export && localFiles && env.LocalFilesOriginal
	if original {
		source := p.MM
		p.MM = originalFileSource{source, p.Key.Channel}
		defer func() { p.MM = source }()
	}
	send := func(mid, text string, files []attachments.Artifact) error {
		for _, part := range delivery.Parts(p.Key, s.ID, r.ID, mid, text, env.Render, files) {
			part.Receipt.Temporary = temporary
			if !temporary {
				part.Receipt.CostFooter = frozenCost
			}
			if err := p.Publish(ctx, part); err != nil {
				if original && len(part.Receipt.Attachments) > 0 && errors.Is(err, delivery.ErrUpload) {
					return delivery.ErrUnconfirmed
				}
				if !errors.Is(err, delivery.ErrUpload) {
					return err
				}
				for _, notice := range delivery.Parts(p.Key, s.ID, r.ID, "attachments_failed", "Could not deliver the result attachments.", env.Render, nil) {
					if err := p.Publish(ctx, notice); err != nil {
						return err
					}
				}
				p.SkipAttachments = true
				if part.Text == "" {
					continue
				}
				if err := p.Publish(ctx, part); err != nil {
					return err
				}
			}
		}
		if original && len(files) > 0 && !p.SkipAttachments {
			client := localOutputClient()
			defer client.CloseIdleConnections()
			// A receipt failure only keeps originals pending at the relay. The
			// next reconciliation can retry from the post, without resending.
			if err := confirmOriginals(ctx, client, p, s.ID, r.ID, mid, files); err != nil {
				trace.log("delivery", "uncertain", "original_receipt_pending")
			}
		}
		return nil
	}
	messages := slices.Clone(s.Messages)
	slices.SortStableFunc(messages, func(a, b conversation.Message) int { return a.Position - b.Position })
	var output attachments.Output
	stopped := p.NoticeExists("attachments_failed", r.ID)
	// Export belongs to the accepted run, not today's workflow. Old local-policy
	// runs without an export hook must not acquire a new failure notice on replay.
	deletedExport := false
	if r.Terminal() && !stopped && export && localFiles {
		deletedExport, err = p.CheckLocalExport(s.ID, r.ID, r.FinalMessageID)
		if err != nil {
			return err
		}
		if !deletedExport && env.LocalFilesOriginal {
			// A confirmed original may have expired at the relay. Verify the
			// receipt before touching the relay or uploading anything again.
			output.Files, err = p.ConfirmedLocalFiles(ctx, s.ID, r.ID, r.FinalMessageID)
			if errors.Is(err, delivery.ErrConflict) {
				return delivery.ErrUnconfirmed
			}
			if err != nil {
				return err
			}
		}
	}
	if r.Terminal() && !stopped && export && !deletedExport && len(output.Files) == 0 {
		if localFiles {
			output, err = e.localOutput(ctx, p, s, r, env, env.LocalFilesOriginal)
		} else {
			output, err = hookOutput(s, r, env, e.Bot.ID)
		}
		if err != nil {
			if errors.Is(err, delivery.ErrAudienceRevoked) {
				return p.RevokeExport(ctx, s.ID, r.ID)
			}
			if errors.Is(err, delivery.ErrCheckUnavailable) {
				return err
			}
			// A temporary read error is not a permanent export failure.
			// A notice would suppress this run's originals on every retry.
			if original && errors.Is(err, delivery.ErrUnconfirmed) {
				return err
			}
			if original && errors.Is(err, delivery.ErrConflict) {
				return delivery.ErrUnconfirmed
			}
			if err = send("attachments_failed", "Could not deliver the result attachments.", nil); err != nil {
				return err
			}
			stopped = true
			p.SkipAttachments = true
			output.Files = nil
		}
	}
	enabled := !w.OrdinaryUse() && feedback.Enabled(r.CreatedAt)
	if enabled && !r.Terminal() {
		temporary = true
		if err = send("feedback_started", "⏳ Принял сообщение. Начинаю обработку.", nil); err != nil {
			return err
		}
		temporary = false
	}
	cost := feedback.Footer(s.Model, feedback.Usage{Input: r.Usage.InputTokens, Cached: r.Usage.CachedInputTokens, Output: r.Usage.OutputTokens, Total: r.Usage.TotalTokens}, r.CreatedAt)
	if previous := p.FrozenCost(s.ID, r.ID); previous != "" {
		cost = previous
	}
	frozenCost = cost
	appendCost := func(text string) string {
		if cost != "" {
			return text + "\n\n" + cost
		}
		return text
	}
	costMessageID := r.FinalMessageID
	if costMessageID == "" {
		for _, m := range messages {
			if m.RunID == r.ID && m.Role == "assistant" && m.Kind == "answer" && m.Position >= 0 {
				costMessageID = m.ID
			}
		}
	}
	hasAnswer := deletedExport
	for _, m := range messages {
		if m.RunID != r.ID || m.Role != "assistant" || m.Position < 0 {
			continue
		}
		if m.Kind == "progress" {
			if (env.Render.Commentary && !enabled || enabled && !r.Terminal()) && m.Text != "" {
				temporary = enabled
				progressID = m.ID
				if err = send(m.ID, m.Text, nil); err != nil {
					return err
				}
				progressID = ""
			}
			temporary = false
			continue
		}
		if m.Kind != "answer" || !r.Terminal() {
			continue
		}
		var files []attachments.Artifact
		if m.ID == r.FinalMessageID && !stopped {
			files = output.Files
		}
		if m.Text == "" && len(files) == 0 {
			continue
		}
		hasAnswer = true
		text := m.Text
		if m.ID == costMessageID && delivery.Failure(r, env.Render) == "" {
			text = appendCost(text)
		}
		if err = send(m.ID, text, files); err != nil {
			return err
		}
	}
	if !r.Terminal() {
		return nil
	}
	if r.FinalMessageID == "" && len(output.Files) > 0 {
		if err = send("attachments_only", appendCost(""), output.Files); err != nil {
			return err
		}
		hasAnswer = true
	}
	if text := delivery.Failure(r, env.Render); text != "" {
		if handled, err := p.ReconcileLegacyFailure(ctx, s.ID, r, env.Render, cost); handled {
			return err
		}
		// Historical Finance notices could be posted without a Core attempt.
		// A missing post after access recovers cannot authorize another write.
		if w.AgentID == "finance" && refusal != nil && r.Status == "cancelled" && r.StopReason != "token_limit" &&
			initial.Delivery == "rejected" && !env.CancellationJournal {
			for _, part := range delivery.Parts(p.Key, s.ID, r.ID, "run_status", appendCost(text), env.Render, nil) {
				part.Receipt.CostFooter = frozenCost
				reply, err := p.ReconcileCancellation(ctx, part)
				if err == nil && reply != "" && part.Receipt.Parts == 1 {
					err = e.verifyCancellation(w, p.Key, env, initial, r.ID, reply)
				}
				if err != nil {
					if errors.Is(err, delivery.ErrUnconfirmed) {
						e.mu.Lock()
						pending := e.outputQueue[r.ID]
						e.mu.Unlock()
						if !pending {
							trace.observe(part.Receipt, "", false, err)
						}
					}
					return err
				}
			}
			return nil
		}
		return send("run_status", appendCost(text), nil)
	}
	if !hasAnswer && !stopped {
		if err = send("empty_result", appendCost("Run finished without a text answer or files."), nil); err != nil {
			return err
		}
	}
	return nil
}
func active(snapshot conversation.Snapshot) (*conversation.Session, *conversation.Run, error) {
	var session *conversation.Session
	var run *conversation.Run
	for i := range snapshot.Sessions {
		s := &snapshot.Sessions[i]
		for j := range s.Runs {
			r := &s.Runs[j]
			if !r.Terminal() {
				if run != nil {
					return nil, nil, errors.New("multiple active runs for thread")
				}
				session, run = s, r
			}
		}
	}
	return session, run, nil
}
func accepted(p pending, snapshot conversation.Snapshot) bool {
	for _, s := range snapshot.Sessions {
		for _, m := range s.Messages {
			if m.Role != "user" {
				continue
			}
			env, err := conversation.Decode(m.Metadata)
			if err == nil && env.Anchor == p.Envelope.Anchor && env.Predecessor == p.Envelope.Predecessor {
				return true
			}
		}
	}
	return false
}
func joinedInput(messages []conversation.InputMessage) string {
	var out strings.Builder
	for _, message := range messages {
		out.WriteString(message.Text)
	}
	return out.String()
}

// A reservation never proves acceptance. Keep unresolved posts out of every batch.
type scriptReservations map[string]bool

// A terminal refusal covers exact versions. All other reservations still
// block by post ID, including any incomplete or uncertain attempt.
func versionedSkillRefusal(key conversation.Key, s conversation.Session, attempt api.FileScriptAttempt) bool {
	if attempt.Status != api.FileScriptAttemptStatusFailed || attempt.Reason != nil || s.ModelRefusals == nil || !s.SandboxUnavailable() {
		return false
	}
	for _, r := range *s.ModelRefusals {
		if r.RequestKey != attempt.RequestKey || r.Anchor != attempt.Anchor || r.Reason == nil || *r.Reason != "session_unavailable" || refusalNotice(r) == "" {
			continue
		}
		env, ok := refusedModelInput(key, s, r)
		if ok && slices.Equal(env.TriggerIDs, attempt.TriggerPostIds) {
			return true
		}
	}
	return false
}

func reservedScriptPosts(key conversation.Key, snapshot conversation.Snapshot) scriptReservations {
	held := scriptReservations{}
	for _, s := range snapshot.Sessions {
		if s.FileScriptAttempts == nil {
			continue
		}
		for _, attempt := range *s.FileScriptAttempts {
			if versionedSkillRefusal(key, s, attempt) {
				continue
			}
			// A partial list must not release the reserved anchor.
			if attempt.Anchor != "" {
				held[attempt.Anchor] = true
			}
			for _, id := range attempt.TriggerPostIds {
				held[id] = true
			}
		}
	}
	return held
}

func (held scriptReservations) overlaps(env conversation.Envelope) bool {
	return held[env.Anchor] || slices.ContainsFunc(env.TriggerIDs, func(id string) bool { return held[id] })
}

// Only Core can attest why an update failed. Its reservation still excludes
// the original posts. A later, independent input can use normal clean admission
// while the same session, predecessor and approved script transition remain.
func scriptScopeChanged(next pending, s *conversation.Session, known map[string]bool) bool {
	if next.Workflow.AgentID == "" || next.Run != "" || next.Session != s.ID || s.FileScriptAttempts == nil {
		return false
	}
	key := next.Envelope.Key()
	last := s.Latest()
	if last == nil || last.ID != next.Predecessor || s.ExternalKey != key.External() {
		return false
	}
	for _, attempt := range *s.FileScriptAttempts {
		if attempt.Status != api.FileScriptAttemptStatusFailed || attempt.Reason == nil ||
			*attempt.Reason != api.FileScriptAttemptReasonServiceScopeChanged ||
			attempt.RequestKey.String() != key.Operation(attempt.Anchor, "run", s.ID, last.ID) ||
			!slices.Contains(attempt.TriggerPostIds, attempt.Anchor) {
			continue
		}
		if slices.ContainsFunc(attempt.TriggerPostIds, func(id string) bool {
			return id == "" || known[id] || id == next.Envelope.Anchor || slices.Contains(next.Envelope.TriggerIDs, id)
		}) {
			continue
		}
		update, err := orpheus.FileScriptUpdate(next.Workflow, *s)
		return err == nil && update != nil
	}
	return false
}

func transfer(snapshot conversation.Snapshot, held scriptReservations) (conversation.Envelope, []conversation.InputMessage, string, bool) {
	descendants := map[string]bool{}
	for _, s := range snapshot.Sessions {
		for _, m := range s.Messages {
			env, err := conversation.Decode(m.Metadata)
			if err == nil {
				descendants[env.Predecessor] = true
			}
		}
	}
	for _, s := range snapshot.Sessions {
		for index, m := range s.Messages {
			if m.Role != "user" || m.Delivery != "rejected" || m.Error != "run_finished_before_delivery" || descendants[m.ID] {
				continue
			}
			env, err := conversation.Decode(m.Metadata)
			if err != nil || env.Kind != "clarification" || held.overlaps(env) {
				continue
			}
			for _, r := range s.Runs {
				if r.ID != m.RunID || r.Status != "completed" || r.StopReason == "token_limit" {
					continue
				}
				messages := []conversation.InputMessage{{Text: m.Text}}
				for j := index - 1; j >= 0; j-- {
					prior := s.Messages[j]
					if prior.RunID != m.RunID || prior.Role != "user" || prior.Delivery != "rejected" || conversation.HasMetadata(prior.Metadata) {
						break
					}
					messages = append([]conversation.InputMessage{{Text: prior.Text}}, messages...)
				}
				env.Kind = "initial"
				env.Predecessor = m.ID
				return env, messages, m.ID, true
			}
		}
	}
	return conversation.Envelope{}, nil, "", false
}

// Thread is called under exclusive thread ownership by the coordinator.
func (e *Engine) Thread(ctx context.Context, w config.Workflow, key conversation.Key, channel mattermost.Channel, inScope bool) error {
	snapshot, err := e.API.Snapshot(ctx, key)
	if err != nil {
		return err
	}
	return e.reconcile(ctx, w, key, channel, inScope, snapshot)
}

func (e *Engine) reconcile(ctx context.Context, w config.Workflow, key conversation.Key, channel mattermost.Channel, inScope bool, snapshot conversation.Snapshot) (result error) {
	if checkpoint := w.AdmissionCheckpoint; checkpoint != nil && (checkpoint.ChannelID != key.Channel || checkpoint.BotID != e.Bot.ID) {
		return errors.New("admission checkpoint binding mismatch")
	}
	if e.heldPost != "" {
		known, _ := snapshot.Known()
		if known[e.heldPost] {
			return errPairUnproved
		}
	}
	// Separate single-answer sessions before the ordinary continuation,
	// publication and history paths. Their external key still owns the question.
	var replies []conversation.Session
	if inScope && key.Workflow == agentcontract.CounselWorkflow {
		snapshot.Sessions, replies = splitReaderSessions(snapshot.Sessions)
	}
	archivedReport, err := e.resumeReportClose(ctx, w, key, snapshot)
	if err != nil {
		return err
	}
	current, run, err := active(snapshot)
	if err != nil {
		return err
	}
	if run != nil && run.CancelRequested {
		if handled, err := e.closeCancelledReport(ctx, w, key, current, run); handled || err != nil {
			return err
		}
	}
	if !inScope {
		traceFrom(ctx).log("route", "skipped", "out_of_scope")
		// Even without access to the native thread, Core's recorded cancellation
		// closes the latest accepted stage. A lost admission is never guessed.
		if run == nil {
			for _, session := range slices.Backward(snapshot.Sessions) {
				if last := session.Latest(); last != nil {
					if _, err := e.closeCancelledReport(ctx, w, key, &session, last); err != nil {
						return err
					}
					break
				}
			}
		}
		e.clear(key)
		if run != nil {
			err = e.API.Cancel(ctx, current.ID, run.ID)
			if orpheus.Code(err) == "run_not_cancellable" {
				return nil
			}
			return err
		}
		return nil
	}
	p := &delivery.Publisher{MM: e.MM, Key: key, BotID: e.Bot.ID}
	readAt := time.Now()
	if err = p.Refresh(ctx); err != nil {
		reason := "thread_read_failed"
		if mattermost.Status(err) == 404 {
			reason = "thread_not_found"
		}
		if mattermost.Status(err) == 403 {
			reason = "thread_read_denied"
		}
		trace := traceFrom(ctx)
		if d := trace.deleted; d != nil {
			d.readFailed = true
			trace.ids = append(trace.ids, d.ids...)
		}
		trace.log("route", "failed", reason)
		if run != nil && (mattermost.Status(err) == 403 || mattermost.Status(err) == 404) {
			cancel := e.traceCancel(trace.deleted, key, *current, *run)
			cancel.log("run", "waiting", "cancel_requested")
			cancelErr := e.API.Cancel(ctx, current.ID, run.ID)
			switch {
			case cancelErr == nil:
				cancel.log("run", "seen", "cancel_acknowledged")
			case orpheus.Code(cancelErr) == "run_not_cancellable":
				if trace.deleted != nil {
					trace.deleted.cancel = nil
				}
				cancel.log("run", "skipped", "run_not_cancellable")
			default:
				cancel.log("run", "uncertain", "cancel_unconfirmed")
				return cancelErr
			}
		}
		return err
	}
	e.excludeHeld(p)
	if run != nil && run.Status == "running" && !run.CancelRequested && !w.Draining && w.ParticipantRouting {
		if _, ok := e.API.(decisionAPI); ok {
			e.observeDecisions(ctx, w, p, *current, *run)
		}
	}
	postCount := len(p.Posts)
	singleAccepted := map[string]bool{}
	// Detect conflicting ordinary and isolated acceptances before any release.
	type heldResult struct {
		env  conversation.Envelope
		task agentcontract.Assignment
	}
	claimed := make([]heldResult, len(replies))
	if len(replies) > 0 {
		ordinary, _ := snapshot.Known()
		for i, session := range replies {
			env, task, err := readerInput(key, session)
			if err != nil || singleAccepted[env.Anchor] || ordinary[env.Anchor] {
				return delivery.ErrBinding
			}
			singleAccepted[env.Anchor] = true
			claimed[i] = heldResult{env, task}
		}
	}
	var replyWait error
	for i, session := range replies {
		env, task := claimed[i].env, claimed[i].task
		if err = e.finishReader(ctx, w, p, session, env, task); err != nil {
			traceFrom(ctx).log("route", "waiting", "reply_unconfirmed")
			// An uncertain write takes priority over an outstanding review.
			if !errors.Is(err, errReviewPending) {
				replyWait = delivery.ErrUnconfirmed
			} else if replyWait == nil {
				replyWait = errReviewPending
			}
		}
	}
	for _, s := range snapshot.Sessions {
		for _, r := range s.Runs {
			if err = e.publish(ctx, p, s, r, w); err != nil {
				if errors.Is(err, errReviewPending) {
					if replyWait == nil {
						replyWait = err
					}
					continue
				}
				// Stop the dependent parts of this run. An unrelated answer or a
				// new explicit request in the same thread must still make progress.
				if errors.Is(err, delivery.ErrUnconfirmed) || errors.Is(err, delivery.ErrRejected) {
					continue
				}
				return err
			}
		}
	}
	if replyWait != nil {
		defer func() {
			if result == nil {
				result = replyWait
			}
		}()
	}
	refresh := len(p.Posts) != postCount
	now := time.Now()
	for _, post := range p.Posts {
		end := time.UnixMilli(post.CreateAt).Add(w.MessageBatchWindow.Value())
		if end.After(readAt) && !end.After(now) {
			refresh = true
		}
	}
	if refresh {
		if err := p.Refresh(ctx); err != nil {
			return err
		}
	}
	if run != nil && !w.OrdinaryUse() {
		_ = e.MM.Typing(ctx, key.Channel, key.Root)
	}
	e.excludeHeld(p)
	if w.Draining {
		traceFrom(ctx).log("queue", "waiting", "draining")
		return nil
	}
	// A decision belongs only to its question, including on a later
	// reconciliation after the original run has already finished.
	if w.ParticipantRouting {
		p.Posts = slices.DeleteFunc(slices.Clone(p.Posts), func(post mattermost.Post) bool { return decisionMessage(post, e.Bot.ID) })
	}
	held := reservedScriptPosts(key, snapshot)
	refused, noticeErr := e.recoverModelRefusals(ctx, w, p, snapshot)
	if noticeErr != nil {
		// Keep the notice retryable without blocking independent input.
		defer func() {
			if result == nil {
				result = noticeErr
			}
		}()
	}
	var declined *pending
	if frozen, ok := e.get(key); ok {
		if frozen.reportParent != nil {
			for _, s := range snapshot.Sessions {
				if s.ID != frozen.reportParent.session {
					continue
				}
				for _, r := range s.Runs {
					if r.ID == frozen.Predecessor && r.CancelRequested {
						if handled, err := e.closeCancelledReport(ctx, w, key, &s, &r); handled || err != nil {
							return err
						}
					}
				}
			}
		}
		if w.AdmissionCheckpoint != nil && frozen.Workflow.EffectiveRevision != w.EffectiveRevision {
			return errors.New("pending admission belongs to a previous ownership period")
		}
		switch {
		case accepted(frozen, snapshot):
			e.clear(key)
		case slices.ContainsFunc(frozen.Envelope.Versions, func(v conversation.Version) bool {
			return refused[v] && slices.Contains(frozen.Envelope.TriggerIDs, v.ID)
		}):
			// A refused version may still be frozen after a lost Core reply.
			// Rebuild the remaining input from the current thread below.
			e.clear(key)
		case frozen.accessRefused && privateRefusals(frozen.Workflow, frozen.Channel):
			if err := e.recordGroupRefusal(ctx, key, frozen); err != nil {
				return err
			}
		case frozen.terminalRejection != "":
			// Core already refused this input. Resume only the notice, even
			// across a file update or a revision change. Then admit new posts.
			if err := e.reject(ctx, p, frozen.Envelope, frozen.Messages, frozen.terminalRejection); err != nil {
				return err
			}
			e.clear(key)
		case held.overlaps(frozen.Envelope):
			// Core now owns the attempt. Rebuild only independent inputs.
			e.clear(key)
		case frozen.Envelope.SessionRefusal != nil:
			// An unconfirmed redemption cannot be submitted twice. An unsent one
			// must go through the full receipt, lifetime and audience check again.
			if frozen.toolAttempted {
				if err := e.reject(ctx, p, frozen.Envelope, frozen.Messages, "Не удалось подтвердить приём вопроса. Автоматически повторять его не буду."); err != nil {
					return err
				}
			}
			e.clear(key)
		case frozen.toolAttempted && frozen.Envelope.FileScripts != nil:
			// Only Core history can settle an uncertain script transition.
			// Do not resubmit it, or move its input to another workspace.
			return errors.New("file script update for Mattermost not confirmed by Orpheus")
		case (frozen.Workflow.ParticipantRouting || w.ParticipantRouting || frozen.Workflow.SkillBundleSHA256 != "" || w.SkillBundleSHA256 != "") &&
			(!w.RetainsRevision(frozen.Workflow.EffectiveRevision) || !slices.Equal(frozen.Workflow.CompatibleSandboxTemplates, w.CompatibleSandboxTemplates)):
			// A missing receipt cannot settle an uncertain request. Never send
			// an unattempted old service selection after a configuration change.
			if !frozen.toolAttempted {
				e.clear(key)
			}
			return nil
		default:
			// A confirmed pre-admission refusal rules out retrying the old
			// target even if a later session list is incomplete or stale.
			targetLost := frozen.declinedRun
			if frozen.Run == "" && frozen.Session != "" {
				for _, session := range snapshot.Sessions {
					if session.ID == frozen.Session && !canContinue(frozen.Workflow, session) {
						if !frozen.toolAttempted && frozen.Workflow.SkillBundleSHA256 != "" && session.ExternalKey == key.External() && session.SandboxUnavailable() {
							// Only the preparation was frozen. Keep the original posts queued.
							e.clear(key)
							e.queued(key, len(frozen.Envelope.TriggerIDs))
							return nil
						}
						targetLost = true
					}
				}
			}
			if frozen.declinedRun && run == nil && len(snapshot.Sessions) > 0 {
				// Core rejected this exact run before acceptance. Rebuild only for
				// the same thread, latest predecessor and confirmed loss of its sandbox.
				last := snapshot.Sessions[len(snapshot.Sessions)-1]
				if last.ID == frozen.Session && last.ExternalKey == key.External() && last.SandboxUnavailable() &&
					last.Latest() != nil && last.Latest().ID == frozen.Predecessor {
					declined = &frozen
				}
			}
			if targetLost && frozen.Workflow.Access != nil && declined == nil {
				// Never reissue under a new snapshot after an uncertain admission.
				if err := e.reject(ctx, p, frozen.Envelope, frozen.Messages, lostProtectedSession); err != nil {
					return err
				}
				e.clear(key)
				return nil
			}
			if targetLost || frozen.Run != "" && (run == nil || run.ID != frozen.Run) {
				// History proves that the clarification was not accepted and
				// its target no longer accepts input. Rebuild admission below:
				// the next run needs fresh revision, session and input indexes.
				if declined == nil {
					e.clear(key)
				}
			} else {
				if frozen.Run != "" && run.Status != "running" {
					return nil
				}
				if !frozen.accessRefused && frozen.Run == "" && e.Reserve != nil && !e.Reserve(key, w) {
					e.trace(key, frozen.Envelope.TriggerIDs...).log("queue", "waiting", "capacity")
					return nil
				}
				return e.submit(ctx, key, frozen, current, run)
			}
		}
	}
	if run == nil && !archivedReport {
		handled, err := e.continueReport(ctx, w, key, channel, snapshot, p)
		if err != nil || handled {
			return err
		}
	}
	var latest *conversation.Session
	if len(snapshot.Sessions) > 0 {
		latest = &snapshot.Sessions[len(snapshot.Sessions)-1]
	}
	initial := latest == nil || !canContinue(w, *latest)
	if run != nil && (w.AgentID != "" || w.OrdinaryUse()) {
		traceFrom(ctx).log("queue", "waiting", "active_run")
		return nil
	}
	if run != nil {
		if run.Status != "running" {
			return nil
		}
		if w.SkillBundleSHA256 != "" || config.SkillDigest(current.LastRunRevision) != "" ||
			current.Revision != w.EffectiveRevision || w.PreviousFileRevision(current.LastRunRevision) {
			// A clarification cannot update a workspace. Verify the last run
			// already owns this release and the exact target commands.
			if current.LastRunRevision != w.EffectiveRevision {
				return nil
			}
			if w.SkillBundleSHA256 != "" {
				if !canContinue(w, *current) {
					return nil
				}
			} else if !w.PreviousFileRevision(current.Revision) {
				return nil
			}
			if update, err := orpheus.FileScriptUpdate(w, *current); err != nil || update != nil {
				return err
			}
		}
		initial = false
	}
	rejected := p.Rejected(func(r delivery.Receipt) bool {
		if w.RetainsRevision(r.Revision) {
			return true
		}
		// Keep only exact post versions with a final refusal across revisions.
		for _, id := range r.TriggerIDs {
			for _, code := range terminalRejections {
				if code == "session_unavailable" || code == "file_script_attempt_conflict" {
					if config.SkillDigest(r.Revision) == "" {
						continue
					}
				} else if !w.ParticipantRouting || r.Revision == "" {
					continue
				}
				if r.RunID == rejectionID(id, r.Revision, rejectionText(code), r.InputHash) {
					return true
				}
			}
		}
		return false
	})
	var known map[string]bool
	if len(held) != 0 {
		// Preserve already accepted history as context. Never fold an
		// unresolved input into a new request as passive text or files.
		var delivered map[string]bool
		known, delivered = snapshot.Known()
		for id := range held {
			if !known[id] || !delivered[id] {
				rejected[id] = true
			}
		}
	}
	// A changed question must not become a command, a different
	// request or passive context. Keep only the original version pending.
	var changed []string
	var verifiedWaiting string
	unverified := 0
	for _, c := range e.releasedInputs(ctx, key, p.Posts) {
		if c.key != key && !slices.ContainsFunc(p.Posts, func(post mattermost.Post) bool { return post.ID == c.id }) {
			continue
		}
		if c.key == key && threadMatch(p.Posts, c.id, c.version) == "" {
			if e.released {
				// The two approved inputs belong to different threads.
				verifiedWaiting = c.waiting
			}
			continue
		}
		accepted, _ := snapshot.Known()
		if !accepted[c.id] && !singleAccepted[c.id] && !rejected[c.id] {
			rejected[c.id] = true
			if c.version == "" {
				unverified++
				e.trace(key, c.id).log("queue", "waiting", "input_original_unconfirmed")
			} else if c.key == key {
				changed = append(changed, c.waiting)
			}
		}
	}
	posts := slices.DeleteFunc(slices.Clone(p.Posts), func(post mattermost.Post) bool {
		return singleAccepted[post.ID] || rejected[post.ID] || reservedMethodCommand(post.Message, e.Bot.Username) ||
			len(refused) != 0 && refused[conversation.PostVersion(post)]
	})
	posts, waitingModels, err := e.modelCommands(ctx, w, channel, p, posts)
	if err == nil && len(posts) > 0 && (privateRefusals(w, channel) ||
		channel.Type == "D" && w.ParticipantRouting && w.AgentID == "mark" && w.Access != nil) {
		// No preference lookup for accepted runs, passive traffic or model commands.
		consumed, _ := snapshot.Known()
		if slices.ContainsFunc(posts, func(post mattermost.Post) bool {
			return !consumed[post.ID] && candidateSkip(post, channel, w, e.Bot, e.Config.AutoContinueFrom) == ""
		}) {
			posts, err = e.filterRefusals(ctx, w, channel, p, posts)
		}
	}
	if err == nil && len(posts) == 0 {
		e.queued(key, waitingModels+len(changed)+unverified)
	}
	if err != nil || len(posts) == 0 {
		return err
	}
	builder := conversation.Builder{Source: e.MM, Config: e.Config, Workflow: w, Bot: e.Bot}
	if w.AutoContinueSingleHumanThreads != nil && *w.AutoContinueSingleHumanThreads {
		builder.ThreadPosts = p.Posts
		builder.FirstAnswerAt, err = p.FirstAnswerAt(ctx, snapshot)
		if err != nil {
			return err
		}
	}
	var runContract conversation.Envelope
	if w.Access != nil {
		if !protectedChannelType(w, channel.Type) || w.Access.BotID != e.Bot.ID {
			return errors.New("protected channel binding mismatch")
		}
		retained := latest
		retainedRun := (*conversation.Run)(nil)
		if latest != nil {
			retainedRun = latest.Latest()
		}
		if run != nil {
			retained, retainedRun = current, run
		}
		previous, provenanceErr := protectedContract(retained, retainedRun, w, key)
		if run != nil {
			if provenanceErr != nil {
				return provenanceErr
			}
			runContract = previous
			allowed := *previous.AccessContext.AllowedInputSubjects
			// Filter before BuildMessages: excluded authors' files must never
			// reach the running sandbox. They stay unaccepted in Mattermost.
			posts = slices.DeleteFunc(posts, func(post mattermost.Post) bool {
				return !slices.Contains(allowed, api.AccessSubject{Namespace: w.Access.Namespace, ID: post.UserID})
			})
		} else if provenanceErr != nil {
			initial = true
		}
		if !initial {
			builder.ContextStart = previous.ContextStart
		}
		// Freeze the same input before the first grant and on a clean retry.
		// A continuation keeps its existing history boundary and file index.
		builder.TriggerOnly = initial || w.Access.LocalPolicy() || w.Access.ConnectorInput ||
			(run == nil && w.ParticipantRouting && w.AgentID != "")
	}
	if run == nil && w.Access != nil {
		var resumed bool
		posts, resumed, err = e.independentMentions(ctx, &builder, key, channel, posts, snapshot, verifiedWaiting)
		if err != nil {
			return err
		}
		initial = initial || resumed
	}
	builder.WaitingMentions = append(builder.WaitingMentions, changed...)
	env, messages, buildErr := builder.BuildMessages(ctx, key, channel, posts, snapshot, initial, time.Now())
	predecessor := ""
	if latest != nil {
		if last := latest.Latest(); last != nil {
			predecessor = last.ID
		}
	}
	if run == nil && w.Access == nil {
		transferSnapshot := snapshot
		if w.AdmissionCheckpoint != nil {
			transferSnapshot.Sessions = slices.DeleteFunc(slices.Clone(snapshot.Sessions), func(s conversation.Session) bool {
				return s.Revision != w.EffectiveRevision
			})
		}
		if t, body, pred, ok := transfer(transferSnapshot, held); ok {
			if initial {
				env, messages, buildErr = builder.RebuildTransfer(ctx, key, channel, posts, transferSnapshot, t, body, time.Now())
			} else {
				env = t
				env.Revision = w.EffectiveRevision
				messages = body
				buildErr = nil
			}
			predecessor = pred
		}
	}
	trace := e.trace(key, env.TriggerIDs...)
	if env.Anchor != "" {
		ctx = trace.bind(ctx)
	}
	e.queued(key, len(env.TriggerIDs)+len(builder.WaitingMentions)+waitingModels+unverified)
	if env.Anchor == "" {
		if buildErr != nil {
			traceFrom(ctx).log("route", "failed", "input_build_failed")
		}
		if buildErr == nil && e.Notify != nil {
			for _, post := range posts {
				delay := time.Until(time.UnixMilli(post.CreateAt).Add(w.MessageBatchWindow.Value()))
				if delay > 0 && delay <= w.MessageBatchWindow.Value() {
					e.trace(key, post.ID).log("queue", "waiting", "batch_window")
					time.AfterFunc(delay, func() { e.Notify(key) })
					break
				}
			}
		}
		return buildErr
	}
	if w.OrdinaryUse() {
		if buildErr != nil {
			return e.rejectOrdinary(ctx, w, key, p, env, messages, posts, ordinaryTooLarge)
		}
		if ordinaryHasFiles(env, posts) {
			return e.rejectOrdinary(ctx, w, key, p, env, messages, posts, ordinaryTextOnly)
		}
	} else if buildErr != nil {
		return e.reject(ctx, p, env, messages, "Message exceeds the input size limit. Split the request.")
	}
	if run != nil && w.Access != nil && w.Access.LocalPolicy() {
		// A second mention gets its own fresh admission when the active run finishes.
		return nil
	}
	if run != nil {
		// Without optional SDK access, keep the entire batch in Mattermost until
		// before_run can prepare it. Never deliver text promising missing local files.
		if len(env.Request.Files) > 0 && e.Sandbox == nil {
			return nil
		}
		if len(env.Request.Files) > 0 {
			accepted := 0
			for _, message := range current.Messages {
				if message.Role != "user" || message.RunID != run.ID {
					continue
				}
				if !conversation.HasMetadata(message.Metadata) {
					continue
				}
				old, err := conversation.Decode(message.Metadata)
				if err != nil {
					return err
				}
				if old.Kind == "clarification" && len(old.Request.Files) > 0 {
					accepted++
				}
			}
			if accepted >= maxAttachmentClarifications {
				return nil
			}
		}
		env.Kind = "clarification"
	}
	if !initial && latest != nil && run == nil {
		// Only a successful preparation has a page. Pin its inputs from Core,
		// so a damaged workspace index can be rebuilt without trusting its links.
		for _, prior := range slices.Backward(latest.Runs) {
			prepared := slices.ContainsFunc(prior.Hooks, func(h conversation.Hook) bool {
				return h.Name == "before_run" && h.Status == "completed"
			})
			if !prepared {
				continue
			}
			accepted, err := contract(*latest, prior)
			if err != nil {
				return err
			}
			env.Request.PreviousIndex = attachments.IndexPath(prior.ID)
			env.Request.PreviousBatch = accepted.Request.BatchRef()
			for _, m := range latest.Messages {
				if m.Role != "user" || m.RunID != prior.ID || m.Delivery != "delivered" {
					continue
				}
				if !conversation.HasMetadata(m.Metadata) {
					continue
				}
				old, err := conversation.Decode(m.Metadata)
				if err != nil {
					return err
				}
				if old.Kind == "clarification" && len(old.Request.Files) > 0 {
					env.Request.DeliveredBatches = append(env.Request.DeliveredBatches, old.Request.BatchRef())
				}
			}
			break
		}
	}
	// The complete linked index is bounded by the transport budget; payload is
	// frozen before the first POST, including the renderer and workflow revision.
	// Freeze the preference that preceded this request, not one posted later
	// while it was queued. Never retarget an active run or a frozen retry.
	modelChosen := false
	if !w.OrdinaryUse() && run == nil && (w.ParticipantModels || latest == nil) {
		if store, ok := e.MM.(chatModels); ok {
			anchor := key.Root
			if w.ParticipantModels {
				anchor = env.Anchor
			}
			for _, post := range p.Posts {
				if post.ID != anchor {
					continue
				}
				settings, err := store.ModelSettings(ctx, e.Bot.ID, key.Channel)
				if err != nil {
					return err
				}
				w.Profile, modelChosen = selectedChatModel(settings, w.Profile, post.CreateAt, post.ID)
				if modelChosen && !initial {
					env.ModelProfile = new(w.Profile)
				}
				break
			}
		}
	}
	if !modelChosen && !w.OrdinaryUse() && initial && latest != nil && modelcommand.InFamily(w.Profile, latest.Profile) {
		w.Profile = latest.Profile
	}
	var liveFileAccess config.Access
	frozen := pending{Workflow: w, Envelope: env, Messages: messages, Predecessor: predecessor}
	if run != nil {
		frozen.Session = current.ID
		frozen.Run = run.ID
	} else if !initial {
		frozen.Session = latest.ID
	}
	trace.log("route", "allowed", "trigger_selected")
	if run == nil && e.Reserve != nil && !e.Reserve(key, w) {
		trace.log("queue", "waiting", "capacity")
		return nil
	}
	if w.Access != nil {
		frozen.Channel = channel
		for _, post := range posts {
			if slices.Contains(env.TriggerIDs, post.ID) {
				frozen.TriggerPosts = append(frozen.TriggerPosts, post)
			}
		}
		if run != nil {
			frozen.Envelope.AccessContext = runContract.AccessContext
			frozen.Envelope.AccessProof = runContract.AccessProof
			for _, message := range messages {
				if !slices.Contains(*runContract.AccessContext.AllowedInputSubjects, message.Subject) {
					return errors.New("unconfirmed input author")
				}
				frozen.Envelope.InputSubjects = append(frozen.Envelope.InputSubjects, message.Subject)
			}
		} else {
			access, proof, err := e.admission(ctx, w, key, env, posts)
			if err != nil {
				if _, denied := errors.AsType[*audienceDenial](err); denied {
					trace.log("route", "denied", "audience_denied")
				} else {
					trace.log("route", "failed", "audience_unconfirmed")
				}
				// Do not turn a recoverable participant mismatch into a public
				// rejection receipt. No submission exists for this reservation.
				if participantGroup(w, channel) {
					if policy := e.Replies; policy != nil && w.ID == agentcontract.CounselWorkflow && w.AgentID == "counsel" && errors.Is(err, errReaderMismatch) {
						return e.startReader(ctx, w, key, frozen, policy)
					}
					return waitingAudience{err}
				}
				// An older, unaccepted mention can own the first batch in this thread.
				// Select the first new eligible mention for its own notice, without dispatching either batch.
				if _, denied := errors.AsType[*audienceDenial](err); denied && !e.noticeDue(w, p, env) {
					builder.Workflow.Since = e.noticeStart(w)
					builder.TriggerOnly = true
					fresh, _, buildErr := builder.BuildMessages(ctx, key, channel, posts, snapshot, true, time.Now())
					if buildErr != nil || fresh.Anchor == "" {
						return buildErr
					}
					_, _, freshErr := e.admission(e.trace(key, fresh.TriggerIDs...).bind(ctx), w, key, fresh, posts)
					if freshErr == nil {
						return nil
					}
					freshInput := pending{Envelope: fresh}
					for _, post := range posts {
						if slices.Contains(fresh.TriggerIDs, post.ID) {
							freshInput.TriggerPosts = append(freshInput.TriggerPosts, post)
						}
					}
					actor, authors := triggerAuthors(freshInput)
					return e.accessNotice(ctx, w, p, fresh, actor, authors, freshErr, "")
				}
				actor, authors := triggerAuthors(frozen)
				return e.accessNotice(ctx, w, p, env, actor, authors, err, "")
			}
			frozen.Envelope.AccessContext = access
			frozen.Envelope.AccessProof = proof
			if w.ParticipantRouting {
				resolved, resolveErr := resolveLiveHumans(ctx, *w.Access, proof.AudienceSubjects)
				if resolveErr != nil {
					return resolveErr
				}
				bound := w
				bound.Access = &resolved
				scope, _, resolveErr := projectAccess(resolved, proof.AudienceSubjects, access.Subject.ID)
				if resolveErr != nil || !reflect.DeepEqual(scope, access.ScopeContext) {
					return errors.New("tool audience changed during admission")
				}
				chosen, checkErr := e.installedTools(ctx, bound, proof.AudienceSubjects)
				if checkErr != nil {
					return checkErr
				}
				liveFileAccess = resolved
				proof.ParticipantTools = chosen
				frozen.Workflow.Services = withGrantedServices(w.Services, chosen)
				if frozen.Session != "" {
					var previous *conversation.AccessProof
					if latest != nil && latest.Latest() != nil {
						prior, readErr := contract(*latest, *latest.Latest())
						if readErr != nil {
							return readErr
						}
						previous = prior.AccessProof
					}
					actual := slices.Clone(latest.Services)
					desired := slices.Clone(frozen.Workflow.Services)
					slices.Sort(actual)
					slices.Sort(desired)
					if previous == nil || !slices.Equal(actual, desired) || !slices.Equal(previous.AudienceSubjects, proof.AudienceSubjects) ||
						scriptScopeChanged(frozen, latest, known) {
						if !modelChosen && modelcommand.InFamily(w.Profile, latest.Profile) {
							frozen.Workflow.Profile = latest.Profile
						}
						fresh, buildErr := e.cleanPending(ctx, frozen)
						if buildErr != nil {
							return buildErr
						}
						frozen = fresh
					}
				}
			}

		}
	}
	if run == nil {
		if err := e.attachFirstReport(ctx, &frozen, snapshot); err != nil {
			return err
		}
		if w.HistoryFilePolicy != nil && frozen.Envelope.Report == nil && frozen.Envelope.AccessProof != nil {
			restoreThreadFiles(&frozen, liveFileAccess, snapshot, posts, e.Config.MaxRequestBytes, nil)
		}
		if w.Access != nil && w.Access.ConnectorInput {
			if frozen.Envelope.Report != nil {
				return errors.New("report stages require their dedicated input contract")
			}
			// Freeze the observed, projected input before signing the assignment.
			if err := e.projectLocalInput(ctx, &frozen); err != nil {
				if participantGroup(w, channel) {
					// Only this fresh admission precedes both e.set and Submit.
					// Never release an attempted submission on the same error.
					e.noteWaitingInput(key, frozen, err)
					return unsubmittedInput{err}
				}
				return err
			}
		}
		if err := corporateAssignment(&frozen); err != nil {
			if participantGroup(w, channel) && reviewedQuestion(key, env.Anchor) && frozen.Envelope.Report == nil {
				// Signing failed before the first submission. Release the slot,
				// leaving the original available for a fresh audience check.
				return waitingAudience{err}
			}
			return err
		}
		if w.AgentID == "finance" && w.ParticipantRouting && frozen.Envelope.Kind == "initial" && frozen.Envelope.Report == nil {
			frozen.Envelope.CancellationJournal = true
		}
	}
	if w.RetryThreadAccess {
		triggers, _ := snapshot.Known()
		frozen.priorThreadInput = len(triggers) > 0
	}
	if run == nil && frozen.Session != "" && frozen.Envelope.Report == nil {
		frozen.Envelope.FileScripts, err = orpheus.FileScriptUpdate(w, *latest)
		if err != nil {
			return err
		}
	}
	if rejected := reconcileSessionRefusal(snapshot, declined, &frozen, time.Now()); rejected != nil {
		if err := e.reject(ctx, p, rejected.Envelope, rejected.Messages, lostProtectedSession); err != nil {
			return err
		}
		e.clear(key)
		return nil
	}
	e.set(key, frozen)
	return e.submit(ctx, key, frozen, current, run)
}

func canContinue(w config.Workflow, s conversation.Session) bool {
	if w.OrdinaryUse() || !s.Reusable(s.Revision) {
		return false
	}
	if w.SkillBundleSHA256 != "" {
		_, _, ok := w.SkillSource(s.SandboxTemplate, s.Revision, s.LastRunRevision)
		return ok
	}
	if config.SkillDigest(s.LastRunRevision) != "" {
		return false
	}
	return w.RetainsRevision(s.Revision) || w.PreviousFileRevision(s.Revision) &&
		(w.PreviousFileRevision(s.LastRunRevision) || s.LastRunRevision == w.EffectiveRevision)
}

// Keep the next run's delivered-batch delta bounded without paging or truncation.
const maxAttachmentClarifications = 32

func (e *Engine) submit(ctx context.Context, key conversation.Key, p pending, current *conversation.Session, run *conversation.Run) error {
	trace := e.trace(key, p.Envelope.TriggerIDs...)
	trace.run = p.Run
	ctx = trace.bind(ctx)
	if p.accessRefused {
		if privateRefusals(p.Workflow, p.Channel) {
			return e.recordGroupRefusal(ctx, key, p)
		}
		if time.Now().Before(p.accessRetryUntil) {
			trace.log("queue", "waiting", "access_retry")
			return nil
		}
		return e.inputAccessNotice(ctx, key, p, "service_access_denied")
	}
	if a := p.Workflow.Access; a.LocalPolicy() {
		if err := validateProtectedContext(p.Envelope, p.Workflow); err != nil {
			return err
		}
		audience, _, err := e.confirmAudience(ctx, p.Workflow, key)
		if err != nil {
			return err
		}
		actor, authors := triggerAuthors(p)
		_, _, err = projectAccess(*a, audience, actor)
		if err == nil {
			err = e.workflowGate(ctx, p.Workflow, p.Envelope, audience, authors)
		}
		if err != nil {
			if _, ok := errors.AsType[*audienceDenial](err); !ok {
				return err
			}
			publisher := &delivery.Publisher{MM: e.MM, Key: key, BotID: e.Bot.ID}
			if readErr := publisher.Refresh(ctx); readErr != nil {
				return readErr
			}
			if err = e.accessNotice(ctx, p.Workflow, publisher, p.Envelope, actor, authors, err, ""); err == nil {
				e.clear(key)
			}
			return err
		}
		if err := e.projectLocalInput(ctx, &p); err != nil {
			return err
		}
		if p.Workflow.OrdinaryUse() {
			// The masking processor can take longer than an observation remains valid.
			if err := e.workflowGate(ctx, p.Workflow, p.Envelope, audience, authors); err != nil {
				return err
			}
		}
	}
	if p.Workflow.TranscribeVoice && !p.VoicePrepared {
		if err := projectVoiceInput(ctx, &p, e.MM, e.Voice, e.Config.MaxRequestBytes); err != nil {
			trace.log("route", "failed", "transcription_failed")
			if !errors.Is(err, transcription.ErrAudio) {
				return err
			}
			publisher := &delivery.Publisher{MM: e.MM, Key: key, BotID: e.Bot.ID}
			if readErr := publisher.Refresh(ctx); readErr != nil {
				return readErr
			}
			err = e.reject(ctx, publisher, p.Envelope, p.Messages, "Could not transcribe this recording. Check its format and size, or send the text.")
			if err == nil {
				e.clear(key)
			}
			return err
		}
		p.VoicePrepared = true
		e.set(key, p)
	}
	if p.Run != "" && len(p.Envelope.Request.Files) > 0 {
		if e.Sandbox == nil {
			trace.log("queue", "waiting", "file_preparation_unavailable")
			return nil
		}
		if current == nil || run == nil {
			return agentbox.ErrRunEnded
		}
		if err := e.Sandbox.Prepare(ctx, *current, *run, p.Workflow, p.Envelope.Request); err != nil {
			if errors.Is(err, agentbox.ErrRunEnded) {
				return nil
			}
			return err
		}
	}
	if stage := p.Envelope.Report; stage != nil {
		card, err := loadReportCard()
		if err != nil {
			return err
		}
		a, err := reportAssignment(p.Envelope, card, e.SourceID)
		if err != nil {
			return err
		}
		if a.ReportJob != nil {
			if err := checkReportWriter(ctx, card, stage, a); err != nil {
				return err
			}
			if err := e.reportRoute(ctx, p.Envelope, a); err != nil {
				return err
			}
		}
		if stage.MethodSubmitPredecessor() != "" {
			if err := e.confirmMethodRegistration(ctx, card, p); err != nil {
				return err
			}
		}
		if _, err := e.reportCommand(ctx, card, p.Envelope); err != nil {
			return err
		}
	}
	if p.Workflow.ParticipantRouting && p.Run == "" {
		proof := p.Envelope.AccessProof
		if proof == nil {
			return errors.New("missing tool proof")
		}
		roster, _, observeErr := e.confirmInputAudience(ctx, p.Workflow, key, p.Envelope.Anchor)
		if observeErr != nil {
			return observeErr
		}
		if !slices.Equal(roster, proof.AudienceSubjects) {
			trace.log("queue", "waiting", "audience_changed")
			if !p.toolAttempted {
				e.clear(key)
			}
			return nil
		}
		bound := p.Workflow
		resolved, resolveErr := resolveLiveHumans(ctx, *bound.Access, roster)
		if resolveErr != nil {
			return resolveErr
		}
		bound.Access = &resolved
		if p.Envelope.AccessContext == nil {
			return errors.New("missing tool access context")
		}
		scope, _, resolveErr := projectAccess(resolved, roster, p.Envelope.AccessContext.Subject.ID)
		if resolveErr != nil || !reflect.DeepEqual(scope, p.Envelope.AccessContext.ScopeContext) {
			trace.log("queue", "waiting", "scope_changed")
			if !p.toolAttempted {
				e.clear(key)
			}
			return nil
		}
		chosen, checkErr := e.installedTools(ctx, bound, roster)
		if checkErr != nil {
			return checkErr
		}
		if !slices.Equal(chosen, proof.ParticipantTools) {
			trace.log("queue", "waiting", "tools_changed")
			if !p.toolAttempted {
				e.clear(key)
			}
			return nil
		}
	}
	// Preparation and audience checks can outlive a paused sandbox. Only
	// before the first attempt may we discard the plan and reread the post.
	if !p.toolAttempted && p.Workflow.SkillBundleSHA256 != "" && p.Session != "" && p.Run == "" && p.Envelope.Report == nil {
		sessions, err := e.API.Sessions(ctx, key.Namespace(), key.External())
		if err != nil {
			return err
		}
		i := slices.IndexFunc(sessions, func(s conversation.Session) bool {
			return s.ID == p.Session && s.ExternalKey == key.External()
		})
		if i < 0 {
			return errors.New("skill session not confirmed by Orpheus")
		}
		if sessions[i].SandboxUnavailable() {
			e.clear(key)
			e.queued(key, len(p.Envelope.TriggerIDs))
			return nil
		}
	}
	if p.Envelope.SessionRefusal != nil && (p.toolAttempted || !time.Now().Before(p.refusalExpires)) {
		p.terminalRejection = rejectionText("session_unavailable")
		e.set(key, p)
		return errors.New("replacement admission no longer valid")
	}
	if !p.toolAttempted {
		if err := e.confirmCheckedInput(ctx, key, p.Envelope.TriggerIDs, p.TriggerPosts); err != nil {
			e.clear(key)
			e.queued(key, len(p.Envelope.TriggerIDs)+len(p.Envelope.WaitingMentions))
			return unsubmittedInput{err}
		}
	}
	certain := !p.toolAttempted
	p.toolAttempted = true
	e.set(key, p)
	var err error
	var got conversation.Accepted
	if p.Envelope.Report != nil {
		got, err = e.submitReport(ctx, p)
	} else {
		got, err = e.API.Submit(ctx, p.Workflow, p.Envelope, p.Messages, p.Session, p.Run, p.Predecessor)
	}
	if err == nil {
		trace.run = got.RunID
		trace.log("run", "started", "core_accepted")
		e.clear(key)
		if e.Notify != nil {
			e.Notify(key)
		}
		return nil
	}
	failure, known := errors.AsType[*orpheus.Error](err)
	if known && certain && p.Workflow.ParticipantRouting && p.Workflow.AgentID != "" && p.Workflow.Access != nil &&
		p.Session != "" && p.Run == "" && p.Envelope.Report == nil && p.Envelope.FileScripts == nil &&
		failure.Status == 409 && failure.Code == "session_unavailable" {
		p.declinedRun = true
		e.set(key, p)
	}
	refusedUpdate := known && failure.Status == 409 && p.Workflow.SkillBundleSHA256 != "" && p.Envelope.FileScripts != nil &&
		(failure.Code == "session_unavailable" || failure.Code == "file_script_attempt_conflict")
	privateDenial := known && privateRefusals(p.Workflow, p.Channel) && (failure.Code == "service_access_denied" || failure.Code == "input_subject_denied")
	switch {
	case privateDenial:
		// A provider outage or an authentication failure is not a decision on this input.
		if failure.Status != 403 {
			trace.log("run", "uncertain", "submission_unconfirmed")
			return err
		}
	case refusedUpdate:
		trace.log("run", "failed", failure.Code)
	default:
		trace.log(submissionResult(orpheus.Code(err)))
	}
	if orpheus.Code(err) == "run_not_accepting_messages" || errors.Is(err, agentbox.ErrRunEnded) {
		// Keep the frozen input until history proves whether it was accepted.
		return nil
	}
	if failure, ok := errors.AsType[*orpheus.Error](err); ok && failure.Status == 409 && failure.Code == "service_scope_changed" && p.Workflow.Access != nil && p.Run == "" && p.Session != "" && p.Envelope.FileScripts == nil {
		clean, buildErr := e.cleanPending(ctx, p)
		if buildErr != nil {
			return buildErr
		}
		if p.Workflow.ParticipantRouting && p.Workflow.AgentID != "" {
			// Recheck the audience even when the provider has already issued
			// an assignment for this invocation.
			access, proof, err := e.admission(ctx, p.Workflow, key, clean.Envelope, p.TriggerPosts)
			if err != nil {
				return err
			}
			if p.Envelope.AccessProof == nil || !slices.Equal(proof.AudienceSubjects, p.Envelope.AccessProof.AudienceSubjects) ||
				p.Envelope.AccessContext == nil || !reflect.DeepEqual(access.ScopeContext, p.Envelope.AccessContext.ScopeContext) {
				e.clear(key)
				return nil
			}
			proof.ParticipantTools = slices.Clone(p.Envelope.AccessProof.ParticipantTools)
			clean.Envelope.AccessProof, clean.Envelope.AccessContext = proof, access
			clean.toolAttempted = false
			if p.Workflow.HistoryFilePolicy != nil && !p.Workflow.Access.ConnectorInput {
				snapshot, readErr := e.API.Snapshot(ctx, key)
				if readErr != nil {
					return readErr
				}
				if accepted(p, snapshot) {
					e.clear(key)
					return nil
				}
				publisher := &delivery.Publisher{MM: e.MM, Key: key, BotID: e.Bot.ID}
				if readErr = publisher.Refresh(ctx); readErr != nil {
					return readErr
				}
				resolved, readErr := resolveLiveHumans(ctx, *p.Workflow.Access, proof.AudienceSubjects)
				if readErr != nil {
					return readErr
				}
				restoreThreadFiles(&clean, resolved, snapshot, publisher.Posts, e.Config.MaxRequestBytes, &p.Envelope.Request)
			}
			if p.Workflow.Access.ConnectorInput {
				if err = e.projectLocalInput(ctx, &clean); err != nil {
					return err
				}
			}
			if err = corporateAssignment(&clean); err != nil {
				return err
			}
			if sameSubmission(p, clean) {
				clean.Envelope.AccessContext = p.Envelope.AccessContext
			}
		}
		e.set(key, clean)
		return e.submit(ctx, key, clean, nil, nil)
	}
	if known && failure.Status == 409 && failure.Code == "session_refusal_conflict" {
		p.terminalRejection = rejectionText("session_unavailable")
		e.set(key, p)
		return err
	}
	if p.Workflow.OrdinaryUse() && err != nil {
		return err
	}
	// Only a definitive refusal of a new run may refresh the admission.
	// Never change an uncertain submission, a report or an active run.
	if failure, ok := errors.AsType[*orpheus.Error](err); ok && failure.Status == 403 && failure.Code == "service_access_denied" &&
		p.Envelope.SessionRefusal == nil && p.Workflow.RetryThreadAccess && p.Workflow.Access != nil && !p.Workflow.Access.LocalPolicy() && p.Run == "" && p.Envelope.Report == nil && p.Envelope.FileScripts == nil && p.priorThreadInput {
		p.accessRefused = true
		e.set(key, p)
		if !p.accessRetryUntil.IsZero() {
			if privateDenial {
				return e.recordGroupRefusal(ctx, key, p)
			}
			return nil
		}
		access, proof, checkErr := e.admission(ctx, p.Workflow, key, p.Envelope, p.TriggerPosts)
		if prior := p.Envelope.AccessContext; checkErr == nil && prior != nil && prior.Subject == access.Subject && prior.InvocationID == access.InvocationID &&
			reflect.DeepEqual(prior.ScopeContext, access.ScopeContext) && reflect.DeepEqual(prior.AllowedInputSubjects, access.AllowedInputSubjects) &&
			reflect.DeepEqual(p.Envelope.AccessProof, proof) {
			p.accessRefused = false
			p.Envelope.AccessContext, p.Envelope.AccessProof = access, proof
			if signErr := corporateAssignment(&p); signErr != nil {
				return signErr
			}
			p.accessRetryUntil = time.Now().Add(2 * time.Minute)
			e.set(key, p)
			return e.submit(ctx, key, p, current, run)
		}
	}
	if privateDenial {
		return e.recordGroupRefusal(ctx, key, p)
	}
	if known && p.Channel.Type == "D" && p.Workflow.ParticipantRouting && p.Workflow.AgentID == "mark" &&
		p.Run == "" && p.Envelope.Report == nil {
		switch failure.Code {
		case "service_access_denied", "input_subject_denied":
			if failure.Status != 403 {
				return err
			}
			// A lost acknowledgement must resume the explanation, not submit the question again.
			p.accessRefused = true
			e.set(key, p)
			return e.inputAccessNotice(ctx, key, p, failure.Code)
		case "service_credentials_unavailable":
			// Do not consume the input or alter the retry decision if the status post fails.
			if failure.Status == 503 && e.inputAccessNotice(ctx, key, p, failure.Code) != nil {
				trace.log("delivery", "failed", "notice_unconfirmed")
			}
			return err
		}
	}
	switch code := orpheus.Code(err); code {
	case "session_unavailable", "file_script_attempt_conflict":
		if !refusedUpdate {
			return err
		}
		fallthrough
	case "service_access_denied", "service_credentials_conflict", "invocation_already_accepted", "access_context_required", "input_subject_denied", "invalid_service_scope", "request_too_large", "environment_too_large", "validation_error", "unknown_profile", "incompatible_model_profile", "unknown_template", "unknown_service":
		if slices.Contains(terminalRejections, code) {
			// Even the thread read can fail before the receipt is written.
			p.terminalRejection = rejectionText(code)
			e.set(key, p)
		}
		publisher := &delivery.Publisher{MM: e.MM, Key: key, BotID: e.Bot.ID}
		if readErr := publisher.Refresh(ctx); readErr != nil {
			return readErr
		}
		if p.Workflow.Access != nil && (code == "service_access_denied" || code == "input_subject_denied") {
			actor, authors := triggerAuthors(p)
			err = e.accessNotice(ctx, p.Workflow, publisher, p.Envelope, actor, authors, &audienceDenial{code: code}, "")
		} else {
			err = e.reject(ctx, publisher, p.Envelope, p.Messages, rejectionText(code))
		}
		if err == nil {
			e.clear(key)
		}
		return err
	}
	return err
}

var terminalRejections = []string{"service_credentials_conflict", "incompatible_model_profile", "session_unavailable", "file_script_attempt_conflict"}

func rejectionText(code string) string {
	switch code {
	case "session_unavailable":
		return "Среда недоступна. Пришлите вопрос и файлы новым сообщением."
	case "file_script_attempt_conflict":
		return "Не удалось принять вопрос. Пришлите его новым сообщением."
	case "incompatible_model_profile":
		// A single part at the minimum supported post size keeps the notice
		// identity stable across restarts with a different size limit.
		return "Модель не подходит. Смените её через /model и повторите вопрос."
	}
	return "Orpheus rejected the request: " + code + ". Check the request or configuration."
}

func rejectionID(anchor, revision, reason, inputHash string) string {
	return anchor + ":" + attachments.ObjectHash([3]string{revision, reason, inputHash})
}

func (e *Engine) reject(ctx context.Context, p *delivery.Publisher, env conversation.Envelope, messages []conversation.InputMessage, reason string) error {
	return e.rejectWithHash(ctx, p, env, attachments.Hash([]byte(joinedInput(messages))), reason)
}

func (e *Engine) rejectWithHash(ctx context.Context, p *delivery.Publisher, env conversation.Envelope, inputHash, reason string) error {
	trace := e.trace(p.Key, env.TriggerIDs...)
	trace.log("route", "denied", "input_rejected")
	prior := p.Observe
	p.Observe = trace.observe
	defer func() { p.Observe = prior }()
	// Each configuration attempt owns its receipt, including a different rejection.
	identity := rejectionID(env.Anchor, env.Revision, reason, inputHash)
	parts := delivery.Parts(p.Key, "", identity, "input_rejected", reason, env.Render, nil)
	for _, part := range parts {
		part.Receipt.TriggerIDs = env.TriggerIDs
		for _, v := range env.Versions {
			if slices.Contains(env.TriggerIDs, v.ID) {
				part.Receipt.InputVersions = append(part.Receipt.InputVersions, v)
			}
		}
		part.Receipt.InputHash = inputHash
		part.Receipt.Revision = env.Revision
		if err := p.Publish(ctx, part); err != nil {
			return err
		}
	}
	return nil
}
func (e *Engine) Validate(ctx context.Context) error {
	me, err := e.MM.Me(ctx)
	if err != nil {
		return err
	}
	if !config.ValidID(me.ID) || me.Username == "" {
		return errors.New("invalid Mattermost bot identity")
	}
	for _, w := range e.Config.Workflows {
		if w.Access != nil && w.Access.BotID != me.ID {
			return errors.New("protected workflow bot binding mismatch")
		}
	}
	e.Bot = me
	e.SourceID = e.Config.Workflows[0].Mattermost.Source(me.ID)
	limit, err := e.MM.MaxPostChars(ctx)
	if err != nil {
		return err
	}
	if limit < 64 {
		return fmt.Errorf("invalid Mattermost post limit")
	}
	e.MaxPostChars = limit
	e.limitPosts(&e.Config)
	return nil
}
func (e *Engine) limitPosts(cfg *config.Config) {
	if e.MaxPostChars <= 0 {
		return
	}
	for i := range cfg.Workflows {
		cfg.Workflows[i].MaxPostChars = min(cfg.Workflows[i].MaxPostChars, e.MaxPostChars)
	}
}

// outputExport decides whether a finished run publishes files and whether they come
// from the local relay. Local-policy and connector-input runs publish files only
// through the pinned local export accepted with their input.
func outputExport(w config.Workflow, env conversation.Envelope, s conversation.Session) (export, local bool) {
	local = env.LocalFiles || s.LocalFiles
	return !w.Access.LocalPolicy() && !env.ConnectorInput || local, local
}
