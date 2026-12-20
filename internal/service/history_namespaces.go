package service

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
)

// Build before admitting events. Only Core session identities from this bot
// can select a retired name. Never infer a route from a post or from a hint.
func (r *Runtime) indexHistory(ctx context.Context) error {
	index := map[conversation.Key]string{}
	for _, w := range r.cfg.Workflows {
		if len(w.HistoryNamespaces) == 0 {
			continue
		}
		for _, id := range append([]string{w.ID}, w.HistoryNamespaces...) {
			sessions, err := r.Engine.API.Sessions(ctx, "mattermost/"+id, "")
			if err != nil {
				return err
			}
			for _, s := range sessions {
				if !strings.HasPrefix(s.ExternalKey, r.Engine.SourceID+":channel:") {
					continue
				}
				key, err := conversation.ParseKey(r.Engine.SourceID, w.ID, s.ExternalKey)
				if err != nil {
					return err
				}
				if prior, ok := index[key]; ok && prior != id {
					return errors.New("ambiguous participant thread history")
				}
				index[key] = id
			}
		}
	}
	r.history = index
	return nil
}
func (r *Runtime) historical(key conversation.Key, w config.Workflow) (conversation.Key, config.Workflow) {
	if id, ok := r.history[key]; ok && w.ParticipantRouting && key.Workflow == w.ID {
		key.Workflow = id
		w.ID = id
	}
	return key, w
}

// An absent registered bot used to be omitted from private bindings. It is
// never removed from the current access check or from a proof that names it.
func matchesPriorProjection(binding config.Access, readers []string, want string) bool {
	if len(binding.IdentityProjection.Subjects) == 0 {
		return false
	}
	digest, err := binding.Digest()
	if err != nil {
		return false
	}
	if digest == want {
		return true
	}
	if len(binding.BotRecipients) == 0 {
		return false
	}
	for _, b := range binding.BotRecipients {
		if slices.Contains(readers, b.ID) {
			return false
		}
	}
	binding.BotRecipients = nil
	binding.IdentityProjection.BotOwnersField = ""
	digest, err = binding.Digest()
	return err == nil && digest == want
}
