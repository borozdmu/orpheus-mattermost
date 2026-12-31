package service

import (
	"context"
	"errors"
	"slices"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

// Only returned before a fresh submission has been frozen or attempted.
type waitingAudience struct{ error }

func (w waitingAudience) Unwrap() error { return w.error }

func participantGroup(w config.Workflow, ch mattermost.Channel) bool {
	return w.ParticipantRouting && w.AgentID != "" && w.Access != nil && !w.OrdinaryUse() && (ch.Type == "G" || ch.Type == "P")
}

// A reference identifies a version, not a grant. Mattermost keeps the input.
// It can only be scheduled again through the normal builder and admission.
func waitingVersion(key conversation.Key, p mattermost.Post) string {
	return attachments.ObjectHash([]any{key, p.UserID, p.CreateAt, conversation.PostVersion(p)})
}

// Keep only a version digest alongside the existing queue gauge. Do not
// attribute a multi-file-post batch failure to an arbitrary author.
func (e *Engine) noteWaitingInput(key conversation.Key, p pending, err error) {
	step, ok := errors.AsType[inputStep](err)
	if !ok {
		return
	}
	rows := p.TriggerPosts
	if len(rows) == 0 || rows[0].ID != p.Envelope.Anchor {
		return
	}
	switch step {
	case "input_text_rejected", "input_text_processor":
		// Attribute a text failure only to one unambiguous original.
		if len(rows) != 1 || len(p.Messages) != 1 || p.Messages[0].PostID != rows[0].ID {
			return
		}
	case "input_file_manifest", "input_file_download", "input_file_limit", "input_file_unavailable", "input_file_changed", "input_file_unconfirmed", "input_batch_limit", "input_file_rejected", "input_file_processor":
		if len(rows[0].FileIDs) == 0 || slices.ContainsFunc(rows[1:], func(post mattermost.Post) bool { return len(post.FileIDs) > 0 }) {
			return
		}
	default:
		return
	}
	hash := waitingVersion(key, rows[0])
	e.mu.Lock()
	defer e.mu.Unlock()
	if q, ok := e.inputQueue[key]; ok {
		q.inputVersion = hash
		e.inputQueue[key] = q
	}
}

func (e *Engine) waitingInput(key conversation.Key) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.inputQueue[key].inputVersion
}

// Select independent mentions before the batch window is applied. Never use
// this for an ongoing run, a frozen submission or a passive continuation.
func (e *Engine) independentMentions(ctx context.Context, b *conversation.Builder, key conversation.Key, ch mattermost.Channel, posts []mattermost.Post, s conversation.Snapshot, verifiedWaiting string) ([]mattermost.Post, bool, error) {
	w := b.Workflow
	if !b.TriggerOnly || !participantGroup(w, ch) {
		return posts, false, nil
	}
	known, _ := s.Known()
	waiting := map[string]bool{}
	for _, session := range s.Sessions {
		if session.ExternalKey != key.External() {
			continue
		}
		for _, m := range session.Messages {
			if m.Role != "user" || m.Delivery != "delivered" {
				continue
			}
			env, err := conversation.Decode(m.Metadata)
			if err == nil && env.Key() == key && env.AccessProof != nil && m.ExternalKey == key.MessageKey(env.Anchor) {
				for _, hash := range env.WaitingMentions {
					waiting[hash] = true
				}
			}
		}
	}
	var candidates []mattermost.Post
	authors := map[string]bool{}
	resume := false
	for _, p := range posts {
		if known[p.ID] || p.ChannelID != key.Channel || p.Root() != key.Root || p.Type != "" || p.Props["from_webhook"] != nil ||
			candidateSkip(p, ch, w, e.Bot, b.Config.AutoContinueFrom) != "" || !conversation.AddressesBot(p.Message, w, e.Bot.Username) ||
			w.AdmissionCheckpoint != nil && !w.AdmissionCheckpoint.Allows(p.ID, p.CreateAt) {
			continue
		}
		saved := len(waiting) > 0 && waiting[waitingVersion(key, p)]
		if start := b.ContextStart; !saved && start != nil && (p.CreateAt < start.CreatedAt || p.CreateAt == start.CreatedAt && p.ID < start.PostID) {
			// A newer question may have moved the boundary while preferences
			// were offline. Only the verified original can resume without a
			// waiting digest in that newer question's Core history.
			if verifiedWaiting == "" || waitingVersion(key, p) != verifiedWaiting {
				continue
			}
			waiting[verifiedWaiting] = true
			saved = true
		}
		resume = resume || saved
		candidates = append(candidates, p)
		authors[p.UserID] = true
	}
	// Do not change healthy batching. A failed input may yield to a
	// later explicit text request, never to passive context or to an edit.
	held := e.waitingInput(key)
	separate := held != "" && w.Access.ConnectorInput && len(candidates) > 1 &&
		held == waitingVersion(key, candidates[0]) && len(candidates[1].FileIDs) == 0
	if len(authors) < 2 && !resume && !separate {
		return posts, false, nil
	}
	// Only partition work here. No recipient is removed from the roster used
	// for the two independent access checks in admission and submit.
	ids, err := e.MM.Audience(ctx, key.Channel)
	if err != nil {
		return nil, false, err
	}
	var ready []mattermost.Post
	for _, p := range candidates {
		if slices.Contains(ids, p.UserID) {
			ready = append(ready, p)
			continue
		}
		b.WaitingMentions = append(b.WaitingMentions, waitingVersion(key, p))
	}
	if separate && len(ready) > 1 && ready[0].ID == candidates[0].ID && ready[1].ID == candidates[1].ID {
		b.WaitingMentions = append(b.WaitingMentions, held)
		return ready[1:2], true, nil
	}
	if len(ready) > 0 && resume && waiting[waitingVersion(key, ready[0])] {
		// A later accepted mention may already have advanced the history boundary.
		// Resume only the matching version in a fresh session with no older context.
		b.ResumeBoundary = b.ContextStart
		b.ContextStart = nil
		return ready[:1], true, nil
	}
	if len(b.WaitingMentions) == 0 {
		return posts, false, nil
	}
	return ready, false, nil
}
