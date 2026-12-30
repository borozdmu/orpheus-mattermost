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

func matches(list []mattermost.Post, id, version string) bool {
	n := 0
	for _, p := range list {
		if p.ID == id {
			n++
			if fingerprint(p) != version {
				return false
			}
		}
	}
	return n == 1
}

func unclaimed(s conversation.Snapshot, k conversation.Key, id string) bool {
	known, _ := s.Known()
	if known[id] {
		return false
	}
	sessions := make(map[string]bool)
	for _, session := range s.Sessions {
		if sessions[session.ID] || session.ID == "" || session.ExternalKey != k.External() {
			return false
		}
		sessions[session.ID] = true
		runs := make(map[string]bool)
		for _, run := range session.Runs {
			env, err := contract(session, run)
			if err != nil || env.Key() != k || runs[run.ID] || run.ID == "" || run.SessionID != session.ID || !run.Terminal() {
				return false
			}
			runs[run.ID] = true
		}
		for _, m := range session.Messages {
			if !runs[m.RunID] || m.ExternalKey == k.MessageKey(id) {
				return false
			}
		}
		if session.FileScriptAttempts != nil {
			for _, a := range *session.FileScriptAttempts {
				if a.Anchor == id || slices.Contains(a.TriggerPostIds, id) {
					return false
				}
			}
		}
		if session.ModelRefusals != nil {
			for _, a := range *session.ModelRefusals {
				if a.Anchor == id {
					return false
				}
				for _, v := range a.Versions {
					if v.ID == id {
						return false
					}
				}
			}
		}
		if session.SessionRefusals != nil {
			for _, a := range *session.SessionRefusals {
				if a.Anchor == id || a.InvocationID == k.Invocation(id) {
					return false
				}
				for _, v := range a.Versions {
					if v.ID == id {
						return false
					}
				}
			}
		}
	}
	return true
}

func inspectPair(ctx context.Context, cfg config.Config, mm reader, core history, req request) ([]string, error) {
	if len(req.Posts) != 2 || len(cfg.Workflows) != 1 {
		return nil, errPairUnproved
	}
	a, b := req.Posts[0], req.Posts[1]
	if a.Channel != b.Channel || a.Root == b.Root || a.ID == b.ID || a.ID == a.Root || b.ID != b.Root {
		return nil, errPairUnproved
	}
	me, err := mm.Me(ctx)
	if err != nil || !me.IsBot || me.DeleteAt != 0 || me.Username == "" || !config.ValidID(me.ID) {
		return nil, errPairUnproved
	}
	ch, err := mm.Channel(ctx, a.Channel)
	if err != nil || !ch.ActiveLocal(a.Channel) || (ch.Type != "P" && ch.Type != "G") {
		return nil, errPairUnproved
	}
	w, err := cfg.Route(ch.ID, ch.Type)
	if err != nil || w == nil || w.ID != "counsel-mattermost-participants" || w.AgentID != "counsel" || !w.ParticipantRouting || w.OrdinaryUse() || w.Access == nil || !w.Access.VerifyAccountCards || w.Access.BotID != me.ID || w.Draining || w.AdmissionCheckpoint != nil {
		return nil, errPairUnproved
	}
	var result []string
	for _, r := range req.Posts {
		if me.ID != r.Bot || !config.ValidID(r.ID) || !config.ValidID(r.Channel) || !config.ValidID(r.Root) {
			return nil, errPairUnproved
		}
		p, err := mm.Post(ctx, r.ID)
		if err != nil || p.ID != r.ID || p.ChannelID != r.Channel || p.Root() != r.Root || p.CreateAt/60000 != r.Minute || p.CreateAt < w.AdmissionFrom().UnixMilli() || p.DeleteAt != 0 || p.EditAt != 0 || p.Type != "" || len(p.FileIDs) != 0 || p.Props["attachments"] != nil || p.Props["from_webhook"] != nil || !config.ValidID(p.UserID) || w.Access.ReceiveOnly(p.UserID) {
			return nil, errPairUnproved
		}
		// Author identity was selected by the real receiver. Do not query profiles
		// or attempt a new admission. Check the same mention rule, with no writes.
		if candidateSkip(p, ch, *w, me, cfg.AutoContinueFrom) != "" || !conversation.AddressesBot(p.Message, *w, me.Username) {
			return nil, errPairUnproved
		}
		version := fingerprint(p)
		scope := transition.Read{Context: ctx, Root: r.Root, Channel: r.Channel}
		thread, err := mm.Thread(scope, r.Root)
		if err != nil || version == "" || !matches(thread, p.ID, version) {
			return nil, errPairUnproved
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
			return nil, errPairUnproved
		}
		k := conversation.Key{Source: w.Mattermost.Source(me.ID), Channel: ch.ID, Root: r.Root, Workflow: w.ID}
		count := 0
		for _, namespace := range append([]string{w.ID}, w.HistoryNamespaces...) {
			probe := k
			probe.Workflow = namespace
			audit, err := delivery.NewAudit(thread, probe, me.ID)
			if err != nil {
				return nil, errPairUnproved
			}
			rejected, err := audit.Rejections()
			if err != nil || slices.Contains(rejected, p.ID) {
				return nil, errPairUnproved
			}
			snapshot, err := core.Snapshot(scope, probe)
			if err != nil || !unclaimed(snapshot, probe, p.ID) {
				return nil, errPairUnproved
			}
			if len(snapshot.Sessions) > 0 {
				count++
				k.Workflow = namespace
			}
		}
		if count > 1 {
			return nil, errPairUnproved
		}
		seen, err := mm.AccessRefusals(ctx, me.ID, k.External())
		if err != nil || seen[waitingVersion(k, p)] {
			return nil, errPairUnproved
		}
		raw, _ := json.Marshal([]any{version, rootVersion, k, me.ID, w.AdmissionFrom().UnixMilli(), w.EffectiveRevision, k.Invocation(p.ID)})
		result = append(result, fmt.Sprintf("%x", sha256.Sum256(raw)))
	}
	return result, nil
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
	if key.Workflow != "counsel-mattermost-participants" {
		return false
	}
	raw, _ := json.Marshal(originAlias(reference{Channel: key.Channel, Root: key.Root, ID: message}))
	return slices.Contains(reviewedOrigins[:], sum(raw))
}

// This transition build is restricted to the two approved anonymous references.
var startupPin = "ce210bdec8c87a5ba0b6d7ea3202f37f09073dbc450f6d1e9db95e9c54bed52f"

const startupFile = ".counsel-transition-v1"

func readStartup(dir string) (request, error) {
	var q request
	f, err := os.OpenFile(filepath.Join(dir, startupFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return q, errPairUnproved
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > 4096 || st.Mode().Perm() != 0440 {
		return q, errPairUnproved
	}
	file := st.Sys().(*syscall.Stat_t)
	if file.Nlink != 1 || file.Uid != 0 && int(file.Uid) != os.Geteuid() {
		return q, errPairUnproved
	}
	b := make([]byte, st.Size())
	if n, err := f.ReadAt(b, 0); err != nil || n != len(b) || json.Unmarshal(b, &q) != nil {
		return q, errPairUnproved
	}
	canonical, err := json.Marshal(q)
	op, parseErr := hex.DecodeString(q.Operation)
	if err != nil || !bytes.Equal(b, canonical) || parseErr != nil || len(op) != 32 {
		return q, errPairUnproved
	}
	return q, nil
}

func (m *Manager) checkPair(ctx context.Context, e *Engine, q request) bool {
	scope, ok := aliases(q)
	raw, err := json.Marshal(scope)
	if !ok || err != nil || sum(raw) != startupPin || len(e.Config.Workflows) != 1 || e.Bot.ID != q.Posts[0].Bot {
		return false
	}
	w := e.Config.Workflows[0]
	namespaces := slices.Clone(w.HistoryNamespaces)
	slices.Sort(namespaces)
	if !slices.Equal(namespaces, []string{"counsel-legal", "counsel-ordinary", "counsel-personal", "counsel-test"}) ||
		w.ID != "counsel-mattermost-participants" || w.AgentID != "counsel" || !w.ParticipantRouting ||
		!strings.HasPrefix(w.Mattermost.BaseURL, "https://") || w.Draining || w.AdmissionCheckpoint != nil ||
		w.Access == nil || !w.Access.VerifyAccountCards || w.Access.BotID != e.Bot.ID || !e.Bot.IsBot || e.API == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	first, err := inspectPair(ctx, e.Config, e.MM, e.API, q)
	if err != nil || len(first) != 2 || first[0] == first[1] {
		return false
	}
	second, err := inspectPair(ctx, e.Config, e.MM, e.API, q)
	return err == nil && slices.Equal(first, second) && ctx.Err() == nil
}

// Called synchronously before Init returns. No listeners, subscriptions, scans
// or delivery workers exist yet. A restarted process cannot reuse a check.
func (m *Manager) startup(ctx context.Context) error {
	required := false
	for _, w := range m.Config.Workflows {
		required = required || w.AgentID == "counsel" || w.ID == "counsel-mattermost-participants"
	}
	dir := m.Config.WorkflowsDir
	if !required {
		if _, err := os.Lstat(filepath.Join(dir, startupFile)); errors.Is(err, os.ErrNotExist) {
			return nil
		}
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
	if err != nil || initial.Posts != nil {
		return errPairUnproved
	}
	if initial.Phase == "released" {
		v, err := hex.DecodeString(initial.Nonce)
		if err != nil || len(v) != 32 {
			return errPairUnproved
		}
		return nil
	}
	if initial.Phase != "armed" || initial.Nonce != "" {
		return errPairUnproved
	}
	var challenge [32]byte
	rand.Read(challenge[:])
	nonce := hex.EncodeToString(challenge[:])
	signal := func(result string) {
		m.Logger.Info("counsel_transition_v1", "operation", initial.Operation, "boot", nonce, "result", result)
	}
	signal("ready")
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
		if !m.checkPair(ctx, e, next) {
			signal("refused")
			<-ctx.Done() // stay closed for a clean stop, never auto-retry a refusal
			return errPairUnproved
		}
		checked = next.Posts
		signal("matched")
	}
}
