package conversation

import (
	"strings"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

// AutoContinueCandidate is the part of the admission rule that a single post can prove.
// Open and private channels use the same author rule. Group channels stay mention-only.
func AutoContinueCandidate(p mattermost.Post, channel mattermost.Channel, w config.Workflow, bot mattermost.User, from time.Time) bool {
	return (channel.Type == "O" || channel.Type == "P") && w.AutoContinueSingleHumanThreads != nil && *w.AutoContinueSingleHumanThreads &&
		p.RootID != "" && !from.IsZero() && p.CreateAt >= from.UnixMilli() && humanAuthoredPost(p, bot.ID) &&
		(strings.TrimSpace(p.Message) != "" || len(p.FileIDs) > 0)
}

func humanAuthoredPost(p mattermost.Post, botID string) bool {
	return p.DeleteAt == 0 && p.UserID != "" && p.UserID != botID &&
		p.Props["from_webhook"] == nil && !strings.HasPrefix(p.Type, "system_")
}

func singleHumanAuthor(posts []mattermost.Post, botID string, userFor func(string) (mattermost.User, error)) (string, error) {
	var human string
	for _, post := range posts {
		if !humanAuthoredPost(post, botID) || post.UserID == human {
			continue
		}
		user, err := userFor(post.UserID)
		if err != nil {
			switch mattermost.Status(err) {
			case 403, 404:
				return "", nil
			default:
				return "", err
			}
		}
		if user.ID != post.UserID {
			return "", nil
		}
		if user.IsBot {
			continue
		}
		if human != "" {
			return "", nil
		}
		human = user.ID
	}
	return human, nil
}
