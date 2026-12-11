package delivery

import (
	"context"
	"strings"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
)

// FirstAnswerAt finds the earliest published answer still visible in the thread.
func (p *Publisher) FirstAnswerAt(ctx context.Context, snapshot conversation.Snapshot) (time.Time, error) {
	type answerKey struct{ session, run, message string }
	answers := make(map[answerKey]bool)
	for _, s := range snapshot.Sessions {
		for _, m := range s.Messages {
			if m.Role == "assistant" && m.Kind == "answer" && m.Position >= 0 {
				answers[answerKey{s.ID, m.RunID, m.ID}] = true
			}
		}
		for _, r := range s.Runs {
			if r.Terminal() && r.FinalMessageID == "" {
				answers[answerKey{s.ID, r.ID, "attachments_only"}] = true
			}
		}
	}
	var first time.Time
	for _, post := range p.Posts {
		receipt, ok := p.receipt(post)
		at := time.UnixMilli(post.CreateAt)
		if !ok || post.RootID != p.Key.Root || (!first.IsZero() && !at.Before(first)) {
			continue
		}
		message, repair := strings.CutPrefix(receipt.MessageID, "attachment_repair:")
		if repair {
			original, artifactID, valid := strings.CutLast(message, ":")
			if !valid || len(receipt.Attachments) != 1 || artifactID != receipt.Attachments[0].ArtifactID {
				continue
			}
			message = original
		}
		if !answers[answerKey{receipt.SessionID, receipt.RunID, message}] {
			continue
		}
		if !repair && strings.TrimSpace(post.Message) != "" {
			first = at
			continue
		}
		for _, artifact := range receipt.Attachments {
			visible, err := p.verified(ctx, post, artifact)
			if err != nil {
				return time.Time{}, err
			}
			if visible {
				first = at
				break
			}
		}
	}
	return first, nil
}
