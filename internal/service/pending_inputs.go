package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
)

// Reuse the protected startup slot. #93 rejects this file on non-Counsel
// receivers, so accidentally starting that binary cannot release the queue.
const holdPin = "ORPHEUS_PENDING_INPUTS_SHA256"

type pendingInputs struct {
	Source, Agent, Workflow, Bot string
	Posts                        []pendingPost
}

// A hold is only a deny list. The original posts remain in Mattermost.
// No admission, receipt, frozen version or access grant is imported.
func (m *Manager) restoreHolds(ctx context.Context, dir, pin string) error {
	invalid := errors.New("unconfirmed pending inputs")
	if len(m.connections) != 1 || len(m.Config.Workflows) != 1 {
		return invalid
	}
	raw, err := startupBytes(dir, 8<<20)
	var q pendingInputs
	if err != nil || sum(raw) != pin || json.Unmarshal(raw, &q) != nil || len(q.Posts) == 0 {
		return invalid
	}
	canonical, err := json.Marshal(q)
	if err != nil || !bytes.Equal(raw, canonical) {
		return invalid
	}
	w := m.Config.Workflows[0]
	if !w.ParticipantRouting || w.Access == nil || !w.Access.VerifyAccountCards || w.AdmissionCheckpoint != nil || w.AgentID == "" || w.AgentID != q.Agent || w.ID != q.Workflow ||
		!config.ValidID(q.Bot) || w.Access.BotID != q.Bot || w.Mattermost.Source(q.Bot) != q.Source {
		return invalid
	}
	threads := map[conversation.Key][]string{}
	held := make(map[string]bool, len(q.Posts))
	for _, p := range q.Posts {
		if !config.ValidID(p.Channel) || !config.ValidID(p.Root) || !config.ValidID(p.ID) || held[p.ID] {
			return invalid
		}
		held[p.ID] = true
		k := conversation.Key{Source: q.Source, Workflow: q.Workflow, Channel: p.Channel, Root: p.Root}
		threads[k] = append(threads[k], p.ID)
	}
	for _, c := range m.connections {
		e := c.runtime.Engine
		if e.API == nil || !e.Bot.IsBot || e.SourceID != q.Source || e.Bot.ID != q.Bot || len(e.heldPosts) != 0 || e.released {
			return invalid
		}
		for k, ids := range threads {
			populated := false
			for _, namespace := range append([]string{w.ID}, w.HistoryNamespaces...) {
				k.Workflow = namespace
				snapshot, err := e.API.Snapshot(ctx, k)
				if err != nil {
					return invalid
				}
				if len(snapshot.Sessions) == 0 {
					continue
				}
				if populated {
					return invalid
				}
				populated = true
				for _, id := range ids {
					if claimStage(snapshot, k, id) != "" {
						return invalid
					}
				}
			}
		}
		e.heldPosts = held
	}
	if m.Logger != nil {
		m.Logger.Info("pending_inputs_v1", "count", len(held), "binding", pin)
	}
	return nil
}

type pendingPost struct{ Channel, Root, ID string }
