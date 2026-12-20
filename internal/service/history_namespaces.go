package service

import (
	"context"
	"errors"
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
