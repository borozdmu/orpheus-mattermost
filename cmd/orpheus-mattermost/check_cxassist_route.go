package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
)

var errCXRoute = errors.New("CXAssist route not confirmed")

// The operator supplies the independently verified private channel type and
// installation. A configuration match says nothing about current membership.
func checkCXAssistRoute(in io.Reader, out io.Writer) error {
	revision := cxAssistRevision(in)
	result := struct {
		EffectiveRevision string
		Match             bool `json:"match"`
	}{revision, revision != ""}
	if json.NewEncoder(out).Encode(result) != nil || !result.Match {
		return errCXRoute
	}
	return nil
}

func cxAssistRevision(in io.Reader) string {
	// Same input budget as check-channel-admission. Reject repeated fields,
	// extra data and partial input without logging the request or load errors.
	r := &io.LimitedReader{R: in, N: 8193}
	dec := json.NewDecoder(r)
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return ""
	}
	p := make(map[string]string)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		var v string
		if err != nil || !ok || p[name] != "" || dec.Decode(&v) != nil || strings.TrimSpace(v) == "" {
			return ""
		}
		p[name] = v
	}
	end, err := dec.Token()
	if err != nil || end != json.Delim('}') || dec.Decode(new(any)) != io.EOF || r.N == 0 ||
		len(p) != 5 || p["channel_type"] != "P" || !config.ValidID(p["chat"]) ||
		!config.ValidID(p["bot_id"]) || p["source"] == "" || p["policy_space_id"] == "" {
		return ""
	}
	if os.Getenv("ORPHEUS_LIVE_AUDIENCE") == "false" {
		return ""
	}
	cfg, err := config.Load()
	if err != nil {
		return ""
	}
	var revision string
	for endpoint, group := range cfg.Groups() {
		if endpoint.Source(p["bot_id"]) != p["source"] {
			continue
		}
		var bot string
		for _, workflow := range group.Workflows {
			if workflow.Access != nil {
				if bot != "" && bot != workflow.Access.BotID {
					return ""
				}
				bot = workflow.Access.BotID
			}
		}
		if bot != p["bot_id"] {
			continue
		}
		w, err := group.Route(p["chat"], p["channel_type"])
		if revision != "" || err != nil || w == nil || w.Draining || !w.ParticipantRouting ||
			w.AgentID != "cxassist" || !slices.Contains(w.Services, "kord") ||
			w.Access == nil || !w.Access.VerifyAccountCards || w.Access.BotID != p["bot_id"] ||
			w.Access.ScopeContext["policy_space_id"] != p["policy_space_id"] ||
			len(w.Access.IdentityProjection.Subjects) != 0 {
			return ""
		}
		revision = w.EffectiveRevision
	}
	return revision
}
