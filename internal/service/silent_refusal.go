package service

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

func privateRefusals(w config.Workflow, ch mattermost.Channel) bool {
	return w.Access != nil && !w.OrdinaryUse() && (ch.Type == "G" || ch.Type == "P" || ch.Type == "O")
}

// Filter exact refused versions before batching, including attachments and
// passive context. A preference never grants access or settles acceptance.
func (e *Engine) filterRefusals(ctx context.Context, w config.Workflow, ch mattermost.Channel, publisher *delivery.Publisher, posts []mattermost.Post) ([]mattermost.Post, error) {
	key := publisher.Key
	seen, err := e.MM.AccessRefusals(ctx, e.Bot.ID, key.External())
	if err != nil {
		return nil, err
	}
	if len(seen) == 0 {
		return posts, nil
	}
	var noticeErr error
	if ch.Type == "D" && w.AgentID == "mark" && w.ParticipantRouting {
		for _, post := range posts {
			version := waitingVersion(key, post)
			if !seen[version] || !seen[noticeReady(version)] {
				continue
			}
			// Only resume the explanation. A missing confirmation must not block a new question.
			if err := e.directRefusal(ctx, w, publisher, post, seen); err != nil {
				e.trace(key, post.ID).log("delivery", "waiting", "notice_unconfirmed")
				if !errors.Is(err, delivery.ErrUnconfirmed) && !errors.Is(err, errNoticeChanged) {
					noticeErr = err
				}
			}
		}
	}
	posts = slices.DeleteFunc(posts, func(p mattermost.Post) bool { return seen[waitingVersion(key, p)] })
	// Keep normal backoff for a transient failure before sending. A fresh
	// question must remain eligible even while an earlier notice is pending.
	if noticeErr != nil && !slices.ContainsFunc(posts, func(post mattermost.Post) bool {
		return candidateSkip(post, ch, w, e.Bot, e.Config.AutoContinueFrom) == ""
	}) {
		return nil, noticeErr
	}
	return posts, nil
}

// Only the final, explicit denial of an input is persisted. Keep the
// existing frozen input until the write is confirmed, even if its reply
// was lost. Recovery retries only the receipt, never the submission.
func (e *Engine) recordGroupRefusal(ctx context.Context, key conversation.Key, p pending) error {
	p.accessRefused = true
	e.set(key, p)
	if err := e.saveDeniedInput(ctx, key, p); err != nil {
		return err
	}
	e.clear(key)
	return nil
}

// Store the exact refused versions without settling any outgoing notice.
func (e *Engine) saveDeniedInput(ctx context.Context, key conversation.Key, p pending, marks ...string) error {
	env := p.Envelope
	if env.Key() != key || len(env.TriggerIDs) == 0 || len(p.TriggerPosts) != len(env.TriggerIDs) {
		return errors.New("missing refusal input")
	}
	versions := make([]string, 0, len(env.TriggerIDs))
	for i, post := range p.TriggerPosts {
		if post.ChannelID != key.Channel || post.Root() != key.Root || post.ID != env.TriggerIDs[i] || !slices.Contains(env.Versions, conversation.PostVersion(post)) {
			return errors.New("refusal binding mismatch")
		}
		versions = append(versions, waitingVersion(key, post))
	}
	versions = append(versions, marks...)
	if err := e.saveRefusal(ctx, key, versions); err != nil {
		return err
	}
	if e.logger != nil {
		e.logger.Warn("access_refusal", "transport", "mattermost", "status", "403", "receipt", mattermost.RefusalID(versions))
	}
	return nil
}

// A refusal can only veto an output. It does not settle a delivery or
// authorize a retry. The per-run domain never matches an input version.
type outputRefusal struct {
	key             string
	observed, saved bool
}

// Core did not acknowledge a verified revocation. Keep that denial in
// memory until Core or the bot's private preferences confirm it.
func (e *Engine) saveOutputRefusal(ctx context.Context, key conversation.Key, hash string) error {
	e.pendingOutputRefusals.Store(hash, struct{}{})
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := e.saveRefusal(ctx, key, []string{hash}); err != nil {
		return err
	}
	e.pendingOutputRefusals.Delete(hash)
	return nil
}

func (e *Engine) saveRefusal(ctx context.Context, key conversation.Key, versions []string) error {
	// A successful HTTP status alone cannot establish that the preference
	// was saved. A read also settles a write whose response was lost.
	writeErr := e.MM.SaveAccessRefusal(ctx, e.Bot.ID, key.External(), versions)
	seen, readErr := e.MM.AccessRefusals(ctx, e.Bot.ID, key.External())
	if readErr != nil || slices.ContainsFunc(versions, func(v string) bool { return !seen[v] }) {
		if writeErr != nil {
			return errors.New("private refusal write not confirmed")
		}
		return errors.New("private refusal readback mismatch")
	}
	return nil
}
