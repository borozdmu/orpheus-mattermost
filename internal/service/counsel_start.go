package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/transition"
)

type reference struct {
	Bot, Channel, Root, ID string
	Minute                 int64
}

// Host-owned, read-only inside the receiver. No bot credentials or post bodies.
type request struct {
	Phase     string
	Operation string
	Nonce     string
	Posts     []reference
}
type reader interface {
	AccessRefusals(context.Context, string, string) (map[string]bool, error)
	Me(context.Context) (mattermost.User, error)
	Channel(context.Context, string) (mattermost.Channel, error)
	Thread(context.Context, string) ([]mattermost.Post, error)
	Post(context.Context, string) (mattermost.Post, error)
}
type history interface {
	Snapshot(context.Context, conversation.Key) (conversation.Snapshot, error)
}

var errPairUnproved = errors.New("source or history not proved")

func fingerprint(p mattermost.Post) string {
	raw, err := json.Marshal([]any{p.ID, p.ChannelID, p.RootID, p.UserID, p.CreateAt, p.EditAt, p.UpdateAt, p.DeleteAt, p.Type, p.Message, p.FileIDs, p.Props})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func threadMatch(list []mattermost.Post, id, version string) pairStage {
	if version == "" {
		return "thread_fingerprint"
	}
	n := 0
	for _, p := range list {
		if p.ID == id {
			n++
			if fingerprint(p) != version {
				return "thread_mismatch"
			}
		}
	}
	if n == 0 {
		return "thread_missing"
	}
	if n != 1 {
		return "thread_duplicate"
	}
	return ""
}

// Values are closed literals. Never include a transport error or an identifier.
type pairStage string

func snapshotStage(err error) pairStage {
	if e, ok := errors.AsType[*orpheus.Error](err); ok && (e.Status == 401 || e.Status == 403) {
		return "core_access"
	}
	switch err.Error() {
	case "incomplete Orpheus page":
		return "core_page"
	case "unexpected startup session", "orpheus namespace mismatch":
		return "core_session"
	case "foreign input in owned Orpheus session", "input batch lacks Mattermost metadata":
		return "core_input"
	default:
		return "core_snapshot"
	}
}

func claimStage(s conversation.Snapshot, k conversation.Key, id string) pairStage {
	known, _ := s.Known()
	if known[id] {
		return "known"
	}
	sessions := make(map[string]bool)
	for _, session := range s.Sessions {
		if sessions[session.ID] || session.ID == "" || session.ExternalKey != k.External() {
			return "session_identity"
		}
		sessions[session.ID] = true
		runs := make(map[string]bool)
		for _, run := range session.Runs {
			env, err := contract(session, run)
			if err != nil {
				return "run_contract"
			}
			if env.Key() != k || runs[run.ID] || run.ID == "" || run.SessionID != session.ID {
				return "run_identity"
			}
			if !run.Terminal() {
				return "run_active"
			}
			runs[run.ID] = true
		}
		for _, m := range session.Messages {
			if !runs[m.RunID] || m.ExternalKey == k.MessageKey(id) {
				return "message_identity"
			}
		}
		if session.FileScriptAttempts != nil {
			for _, a := range *session.FileScriptAttempts {
				if a.Anchor == id || slices.Contains(a.TriggerPostIds, id) {
					return "file_attempt"
				}
			}
		}
		if session.ModelRefusals != nil {
			for _, a := range *session.ModelRefusals {
				if a.Anchor == id {
					return "model_refusal"
				}
				for _, v := range a.Versions {
					if v.ID == id {
						return "model_refusal"
					}
				}
			}
		}
		if session.SessionRefusals != nil {
			for _, a := range *session.SessionRefusals {
				if a.Anchor == id || a.InvocationID == k.Invocation(id) {
					return "session_refusal"
				}
				for _, v := range a.Versions {
					if v.ID == id {
						return "session_refusal"
					}
				}
			}
		}
	}
	return ""
}

// These observations identify inputs, never a reusable access grant.
type checkedInput struct {
	key                        conversation.Key
	id, version, waiting, seal string
}

func inspectPair(ctx context.Context, cfg config.Config, mm reader, core history, req request) ([]checkedInput, pairStage) {
	if len(req.Posts) != 2 || len(cfg.Workflows) != 1 {
		return nil, "pair_shape"
	}
	a, b := req.Posts[0], req.Posts[1]
	if a.Channel != b.Channel || a.Root == b.Root || a.ID == b.ID || a.ID == a.Root || b.ID != b.Root {
		return nil, "pair_shape"
	}
	me, err := mm.Me(ctx)
	if err != nil {
		return nil, "bot_read"
	}
	if !me.IsBot || me.DeleteAt != 0 || me.Username == "" || !config.ValidID(me.ID) {
		return nil, "bot_identity"
	}
	ch, err := mm.Channel(ctx, a.Channel)
	if err != nil {
		return nil, "channel_read"
	}
	if !ch.ActiveLocal(a.Channel) {
		switch {
		case ch.ID != a.Channel || a.Channel == "":
			return nil, "channel_identity"
		case ch.DeleteAt != 0:
			return nil, "channel_deleted"
		case ch.Shared == mattermost.SharedChannel:
			return nil, "channel_not_local"
		default:
			return nil, "channel_local_unknown"
		}
	}
	switch ch.Type {
	case "P", "G":
	case "O":
		return nil, "channel_open"
	case "D":
		return nil, "channel_direct"
	default:
		return nil, "channel_type"
	}
	w, err := cfg.Route(ch.ID, ch.Type)
	if err != nil || w == nil || w.ID != "counsel-mattermost-participants" || w.AgentID != "counsel" || !w.ParticipantRouting || w.OrdinaryUse() || w.Access == nil || !w.Access.VerifyAccountCards || w.Access.BotID != me.ID || w.Draining || w.AdmissionCheckpoint != nil {
		return nil, "channel_route"
	}
	var result []checkedInput
	files := make(map[string]bool)
	for _, r := range req.Posts {
		if me.ID != r.Bot || !config.ValidID(r.ID) || !config.ValidID(r.Channel) || !config.ValidID(r.Root) {
			return nil, "post_reference"
		}
		p, err := mm.Post(ctx, r.ID)
		switch {
		case err != nil:
			return nil, "post_read"
		case p.ID != r.ID || p.ChannelID != r.Channel || p.Root() != r.Root:
			return nil, "post_identity"
		case p.CreateAt/60000 != r.Minute:
			return nil, "post_time"
		case p.CreateAt < w.AdmissionFrom().UnixMilli():
			return nil, "post_cutover"
		case p.DeleteAt != 0:
			return nil, "post_deleted"
		case p.EditAt != 0:
			return nil, "post_edited"
		case p.Type != "":
			return nil, "post_type"
		case len(p.FileIDs) != 0 && (p.Props["forwarded_post"] != nil || p.Props["from_bot"] != nil || p.Props[delivery.Property] != nil):
			return nil, "post_type"
		case p.Props["attachments"] != nil:
			return nil, "post_attachments"
		case p.Props["from_webhook"] != nil:
			return nil, "post_webhook"
		case !config.ValidID(p.UserID) || w.Access.ReceiveOnly(p.UserID):
			return nil, "post_author"
		}

		// Only the two pinned posts reach this check. The fingerprint binds
		// ordered native IDs to the direct post and thread on both passes.
		// Metadata and bytes remain subject to normal admission after release.
		for _, id := range p.FileIDs {
			if !config.ValidID(id) || files[id] {
				return nil, "post_files"
			}
			files[id] = true
		}

		// Author identity was selected by the real receiver. Do not query profiles
		// or attempt a new admission. Check the same mention rule, with no writes.
		switch candidateSkip(p, ch, *w, me, cfg.AutoContinueFrom) {
		case "":
		case "own_post":
			return nil, "post_own"
		case "empty_post":
			return nil, "post_empty"
		case "no_trigger":
			return nil, "post_no_trigger"
		default:
			return nil, "post_skip"
		}
		if !conversation.AddressesBot(p.Message, *w, me.Username) {
			return nil, "post_mention"
		}
		version := fingerprint(p)
		scope := transition.Read{Context: ctx, Root: r.Root, Channel: r.Channel}
		thread, err := mm.Thread(scope, r.Root)
		if err != nil {
			return nil, "thread_read"
		}
		if failed := threadMatch(thread, p.ID, version); failed != "" {
			return nil, failed
		}
		rootVersion := ""
		roots := 0
		for _, item := range thread {
			if item.ID == r.Root && item.ChannelID == ch.ID && item.RootID == "" && item.DeleteAt == 0 {
				rootVersion = fingerprint(item)
				roots++
			}
		}
		if roots != 1 || rootVersion == "" {
			return nil, "thread_root"
		}
		k := conversation.Key{Source: w.Mattermost.Source(me.ID), Channel: ch.ID, Root: r.Root, Workflow: w.ID}
		count := 0
		for _, namespace := range append([]string{w.ID}, w.HistoryNamespaces...) {
			probe := k
			probe.Workflow = namespace
			audit, err := delivery.NewAudit(thread, probe, me.ID)
			if err != nil {
				return nil, "thread_audit"
			}
			rejected, err := audit.Rejections()
			if err != nil {
				return nil, "rejection_audit"
			}
			if slices.Contains(rejected, p.ID) {
				return nil, "prior_rejection"
			}
			snapshot, err := core.Snapshot(scope, probe)
			if err != nil {
				return nil, snapshotStage(err)
			}
			if refused := claimStage(snapshot, probe, p.ID); refused != "" {
				return nil, refused
			}

			if len(snapshot.Sessions) > 0 {
				count++
				k.Workflow = namespace
			}
		}
		if count > 1 {
			return nil, "multiple_namespaces"
		}
		seen, err := mm.AccessRefusals(ctx, me.ID, k.External())
		if err != nil {
			return nil, "receipt_read"
		}
		if seen[waitingVersion(k, p)] {
			return nil, "prior_access_refusal"
		}
		raw, _ := json.Marshal([]any{version, rootVersion, k, me.ID, w.AdmissionFrom().UnixMilli(), w.EffectiveRevision, k.Invocation(p.ID)})
		result = append(result, checkedInput{key: k, id: p.ID, version: version, waiting: waitingVersion(k, p), seal: sum(raw)})
	}
	return result, ""
}

func sum(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

type pairScope [2][3]string

func aliases(q request) (pairScope, bool) {
	var scope pairScope
	if v, err := hex.DecodeString(q.Nonce); err != nil || len(v) != 32 || len(q.Posts) != 2 {
		return pairScope{}, false
	}
	a, b := q.Posts[0], q.Posts[1]
	if a.Bot != b.Bot || a.Channel != b.Channel || a.Root == b.Root || a.ID == b.ID || a.ID == a.Root || b.ID != b.Root {
		return pairScope{}, false
	}
	for i, p := range q.Posts {
		if p.Minute != [2]int64{29974248, 29974253}[i] || !config.ValidID(p.Channel) ||
			!config.ValidID(p.Bot) || !config.ValidID(p.Root) || !config.ValidID(p.ID) {
			return pairScope{}, false
		}
		scope[i] = originAlias(p)
	}
	return scope, true
}

func originAlias(p reference) (row [3]string) {
	for j, id := range []string{"", p.Root, p.ID} {
		pre := []string{"counsel.mm", p.Channel}
		if id != "" {
			pre = append(pre, id)
		}
		b, _ := json.Marshal(pre)
		row[j] = sum([]byte(strings.ReplaceAll(string(b), ",", ", ")))[:16]
	}
	return row
}

// SHA-256 of each anonymous row already bound together by startupPin.
// These select extra checks only, never permission to run or deliver.
var reviewedOrigins = [2]string{"02f232ac17184ba48d1f2b15fcbbdd89159ec88fbbd4de9ff644d77373e59c31", "9ac0edde3b1e81c5418fd4181c0ba8ea594b0b22ff0e375bf611d2bb1587b32b"}

func reviewedQuestion(key conversation.Key, message string) bool {
	return key.Workflow == "counsel-mattermost-participants" && reviewedOrigin(key, message)
}

// Check the same origins even if history selected an older namespace.
func reviewedOrigin(key conversation.Key, message string) bool {
	raw, _ := json.Marshal(originAlias(reference{Channel: key.Channel, Root: key.Root, ID: message}))
	return slices.Contains(reviewedOrigins[:], sum(raw))
}

// This transition build is restricted to the two approved anonymous references.
var startupPin = "ce210bdec8c87a5ba0b6d7ea3202f37f09073dbc450f6d1e9db95e9c54bed52f"

const startupFile = ".counsel-transition-v1"

func startupBytes(dir string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(filepath.Join(dir, startupFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errPairUnproved
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > limit || st.Mode().Perm() != 0440 {
		return nil, errPairUnproved
	}
	file := st.Sys().(*syscall.Stat_t)
	if file.Nlink != 1 || file.Uid != 0 && int(file.Uid) != os.Geteuid() {
		return nil, errPairUnproved
	}
	b := make([]byte, st.Size())
	if n, err := f.ReadAt(b, 0); err != nil || n != len(b) {
		return nil, errPairUnproved
	}
	return b, nil
}

func readStartup(dir string) (request, error) {
	var q request
	b, err := startupBytes(dir, 4096)
	if err != nil || json.Unmarshal(b, &q) != nil {
		return q, errPairUnproved
	}
	canonical, err := json.Marshal(q)
	op, parseErr := hex.DecodeString(q.Operation)
	if err != nil || !bytes.Equal(b, canonical) || parseErr != nil || len(op) != 32 {
		return q, errPairUnproved
	}
	return q, nil
}

func pairBinding(e *Engine, q request) pairStage {
	scope, ok := aliases(q)
	raw, err := json.Marshal(scope)
	if !ok || err != nil || sum(raw) != startupPin {
		return "pair_pin"
	}
	if len(e.Config.Workflows) != 1 || e.Bot.ID != q.Posts[0].Bot {
		return "workflow"
	}
	w := e.Config.Workflows[0]
	namespaces := slices.Clone(w.HistoryNamespaces)
	slices.Sort(namespaces)
	if !slices.Equal(namespaces, []string{"counsel-legal", "counsel-ordinary", "counsel-personal", "counsel-test"}) {
		return "history_namespaces"
	}
	if w.ID != "counsel-mattermost-participants" || w.AgentID != "counsel" || !w.ParticipantRouting ||
		!strings.HasPrefix(w.Mattermost.BaseURL, "https://") || w.AdmissionCheckpoint != nil ||
		w.Access == nil || !w.Access.VerifyAccountCards || w.Access.BotID != e.Bot.ID {
		return "workflow"
	}
	if !e.Bot.IsBot {
		return "bot_identity"
	}
	if e.API == nil {
		return "core_client"
	}
	return ""
}

func (m *Manager) checkPair(ctx context.Context, e *Engine, q request) pairStage {
	if failed := pairBinding(e, q); failed != "" {
		return failed
	}
	// Only the passive hold can be proved while admission is paused.
	if e.Config.Workflows[0].Draining {
		return "workflow"
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	first, failed := inspectPair(ctx, e.Config, e.MM, e.API, q)
	if failed != "" {
		return failed
	}
	if len(first) != 2 || first[0].seal == first[1].seal {
		return "pair_identity"
	}
	second, failed := inspectPair(ctx, e.Config, e.MM, e.API, q)
	if failed != "" {
		return failed
	}
	if !slices.Equal(first, second) {
		return "pair_changed"
	}
	if ctx.Err() != nil {
		return "deadline"
	}
	e.checkedInputs = first
	return ""
}

// Match the native ID within this bot's source even if the current
// post claims a different root. Do not remove any other thread history.
func (e *Engine) excludeHeld(p *delivery.Publisher) {
	if len(e.heldPosts) == 0 {
		return
	}
	held := func(post mattermost.Post) bool { return e.heldPosts[post.ID] }
	if slices.ContainsFunc(p.Posts, held) {
		p.Posts = slices.DeleteFunc(slices.Clone(p.Posts), held)
	}
}

// Check only the pinned trigger. Subsequent posts in the same thread
// are independent. Never turn a later observation into a new baseline.
func (e *Engine) confirmCheckedInput(ctx context.Context, key conversation.Key, triggers []string, posts []mattermost.Post) error {
	if e.released || len(e.heldPosts) > 0 {
		for _, id := range triggers {
			if e.heldPosts[id] || e.released &&
				reviewedOrigin(key, id) && !slices.ContainsFunc(posts, func(p mattermost.Post) bool { return p.ID == id }) {
				return inputStep("input_source_changed")
			}
		}
	}
	for _, c := range e.releasedInputs(ctx, key, posts) {
		if !slices.Contains(triggers, c.id) {
			continue
		}
		if key != c.key || threadMatch(posts, c.id, c.version) != "" {
			return inputStep("input_source_changed")
		}
		current, err := e.MM.Post(ctx, c.id)
		if err != nil || fingerprint(current) != c.version {
			return inputStep("input_source_changed")
		}
	}
	return nil
}

// Called synchronously before Init returns. No listeners, subscriptions, scans
// or delivery workers exist yet. A restarted process cannot reuse a check.
func (m *Manager) startup(ctx context.Context) error {
	required := false
	for _, w := range m.Config.Workflows {
		required = required || w.AgentID == "counsel" || w.ID == "counsel-mattermost-participants"
	}
	dir := m.Config.WorkflowsDir
	pin, spelled := os.LookupEnv(holdPin)
	if !required {
		if !spelled {
			if _, err := os.Lstat(filepath.Join(dir, startupFile)); errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return errPairUnproved
		}
		return m.restoreHolds(ctx, dir, pin)
	}
	if spelled {
		return errPairUnproved
	}
	if len(m.connections) != 1 || len(m.Config.Workflows) != 1 {
		return errPairUnproved
	}
	var e *Engine
	for _, c := range m.connections {
		e = c.runtime.Engine
	}
	initial, err := readStartup(dir)
	if err != nil {
		return errPairUnproved
	}
	// A previously released pair, not a new check. The second post has
	// no trusted baseline. The protected record grants no admission and
	// deliberately cannot start an older receiver.
	if initial.Phase == "held" {
		if pairBinding(e, initial) != "" || e.SourceID != e.Config.Workflows[0].Mattermost.Source(e.Bot.ID) {
			return errPairUnproved
		}
		e.heldPosts = map[string]bool{initial.Posts[1].ID: true}
		e.released = true
		raw, _ := json.Marshal(initial)
		m.Logger.Info("counsel_transition_v1", "operation", initial.Operation, "result", "held", "binding", sum(raw))
		return nil
	}
	if initial.Posts != nil {
		return errPairUnproved
	}
	if initial.Phase == "released" {
		v, err := hex.DecodeString(initial.Nonce)
		if err != nil || len(v) != 32 {
			return errPairUnproved
		}
		e.released = true
		return nil
	}
	if initial.Phase != "armed" || initial.Nonce != "" {
		return errPairUnproved
	}
	var challenge [32]byte
	rand.Read(challenge[:])
	nonce := hex.EncodeToString(challenge[:])
	const event = "counsel_transition_v1"
	log := m.Logger.With("operation", initial.Operation, "boot", nonce)
	log.Info(event, "result", "ready")
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	var checked []reference
	for {
		select {
		case <-ctx.Done():
			return errPairUnproved
		case <-ticker.C:
		}
		next, err := readStartup(dir)
		if err != nil || next.Operation != initial.Operation {
			return errPairUnproved
		}
		if next.Phase == "armed" && checked == nil && next.Nonce == "" && next.Posts == nil {
			continue
		}
		if next.Nonce != nonce {
			return errPairUnproved
		}
		if next.Phase == "released" && checked != nil && next.Posts == nil && ctx.Err() == nil {
			e.released = true
			// A receipt is not a transition event. Do not expose source IDs
			// here or block unrelated traffic on the preference service.
			save, stop := context.WithTimeout(ctx, 10*time.Second)
			for _, c := range e.checkedInputs {
				// Reconciliation independently verifies persistence, and
				// holds only this question if confirmation is unavailable.
				e.original(save, c.key, c.id)
			}
			stop()
			return nil
		}
		if next.Phase != "check" {
			return errPairUnproved
		}
		if checked != nil {
			if !slices.Equal(next.Posts, checked) {
				return errPairUnproved
			}
			continue
		}
		if stage := m.checkPair(ctx, e, next); stage != "" {
			log.Info(event, "result", "refused", "stage", string(stage))
			<-ctx.Done() // stay closed for a clean stop, never auto-retry a refusal
			return errPairUnproved
		}
		checked = next.Posts
		log.Info(event, "result", "matched")
	}
}
