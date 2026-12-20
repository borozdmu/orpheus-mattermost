package config

import (
	"errors"
	"maps"
	"slices"
)

// ValidateStateRefs reserves old state partitions independently of agent roles.
// A migration must name every route explicitly, including denied routes. An
// alias never grants access and may not name another binding or another chat.
func ValidateStateRefs(workflows []Workflow) error {
	roots := make(map[string]bool, len(workflows))
	for _, w := range workflows {
		roots[w.ID] = true
	}
	owners := map[string]bool{}
	for _, w := range workflows {
		if h := w.HistoryFilePolicy; h != nil && (!w.ParticipantRouting || len(w.HistoryNamespaces) == 0 || len(w.ParticipantTools) == 0 || w.Access == nil || !w.Access.VerifyAccountCards || w.Access.LocalPolicy() || w.Access.ConnectorInput || !namePattern.MatchString(h.PolicySpace)) {
			return errors.New("history_file_policy requires a verified participant route and a retired policy")
		}
		for _, ref := range w.HistoryNamespaces {
			if !w.ParticipantRouting || !namePattern.MatchString(ref) || roots[ref] || owners[ref] {
				return errors.New("history_namespaces must identify retired partitions of one participant route")
			}
			owners[ref] = true
		}
		explicit := false
		for _, route := range w.ChatAccess {
			explicit = explicit || route.StateRef != ""
		}
		if !explicit {
			continue
		}
		for _, route := range w.ChatAccess {
			ref := route.StateRef
			if !namePattern.MatchString(ref) || owners[ref] || roots[ref] && ref != w.ID {
				return errors.New("state_ref must name a unique state partition owned by this binding")
			}
			owners[ref] = true
		}
	}
	return nil
}

// SameStateRefs prevents SIGHUP from moving existing state between chats.
// Changing state ownership requires a drained, independently checked restart.
func SameStateRefs(a, b []Workflow) bool {
	refs := func(workflows []Workflow) map[[3]string]string {
		result := map[[3]string]string{}
		for _, w := range workflows {
			for _, ref := range w.HistoryNamespaces {
				result[[3]string{w.ID, w.AgentID, "history:" + ref}] = ref
			}
			for chat, route := range w.ChatAccess {
				if route.StateRef != "" {
					result[[3]string{w.ID, w.AgentID, chat}] = route.StateRef
				}
			}
		}
		return result
	}
	return maps.Equal(refs(a), refs(b))
}

// StateWorkflows resolves current authority and per-channel modes before old
// session namespaces are discovered. Denied or unknown routes are omitted.
func (c Config) StateWorkflows() []Workflow {
	if ValidateStateRefs(c.Workflows) != nil {
		return nil
	}
	var result []Workflow
	for _, w := range c.Workflows {
		if len(w.ChatAccess) == 0 {
			result = append(result, w)
			continue
		}
		for _, chat := range w.IncludeIDs {
			child, err := w.ForChat(chat)
			if err == nil {
				result = append(result, child)
			}
		}
	}
	return result
}

// StateWorkflow resolves an old namespace only for its configured channel.
func (c Config) StateWorkflow(id, chat string) *Workflow {
	for _, w := range c.StateWorkflows() {
		if (w.ID == id || slices.Contains(w.HistoryNamespaces, id)) && (len(w.IncludeIDs) == 0 || slices.Contains(w.IncludeIDs, chat)) && !slices.Contains(w.ExcludeIDs, chat) {
			if w.ParticipantRouting {
				if slices.ContainsFunc(c.Workflows, func(other Workflow) bool { return slices.Contains(other.IncludeIDs, chat) }) {
					return nil
				}
				resolved, err := w.ForChat(chat)
				if err != nil {
					return nil
				}
				resolved.ID = id
				return &resolved
			}
			return &w
		}
	}
	return nil
}

// CapacityKey keeps an agent's concurrency limit independent of state aliases.
func (w Workflow) CapacityKey() string {
	if w.AgentID != "" {
		return "agent/" + w.AgentID
	}
	return "workflow/" + w.ID
}

// StateCapacityKey identifies ownership even after a route is denied. Closing
// admission does not prove that an existing or uncertain run has finished.
// This lookup returns no route, authority or permission to use old state.
func (c Config) StateCapacityKey(id, chat string) string {
	for _, w := range c.Workflows {
		if w.ID == id || slices.Contains(w.HistoryNamespaces, id) {
			return w.CapacityKey()
		}
		if route, ok := w.ChatAccess[chat]; ok && route.StateRef == id {
			return w.CapacityKey()
		}
	}
	return "workflow/" + id
}
