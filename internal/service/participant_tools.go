package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"uuid"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	api "github.com/orpheus-agents/orpheus/client"
)

// Reuse the authenticated directory connection, never model-provided IDs or
// service names. Provider alone decides what this roster may use.
func participantTools(ctx context.Context, w config.Workflow, roster []string) ([]string, error) {
	denied := errors.New("participant tools unavailable")
	if w.Access == nil || !w.ParticipantRouting || !w.Access.VerifyAccountCards || !slices.Contains(roster, w.Access.BotID) {
		return nil, denied
	}
	a, err := resolveLiveHumans(ctx, *w.Access, roster)
	if err != nil {
		return nil, denied
	}
	recipients := 1
	people := map[string]config.SubjectID{}
	bots := map[string]map[string]config.SubjectID{}
	for _, id := range roster {
		if id == a.BotID {
			continue
		}
		if a.IsServiceRecipient(id) {
			recipients++
			continue
		}
		if b := a.RegisteredBot(id); b != nil {
			bots[id] = map[string]config.SubjectID{"bot_id": b.BotID, "owner_user_id": b.OwnerUserID}
			continue
		}
		person, ok := a.IdentityProjection.Subjects[id]
		if !ok {
			return nil, denied
		}
		people[id] = person
	}
	if len(people) == 0 || len(people)+len(bots)+recipients != len(roster) {
		return nil, denied
	}
	address, err := accountDirectoryURL(sharedProviderDirectory)
	token := os.Getenv("ORPHEUS_ACCOUNT_DIRECTORY_TOKEN")
	if err != nil || len(token) < 32 || strings.ContainsAny(token, "\r\n") {
		return nil, denied
	}
	id := uuid.New().String()
	data, err := json.Marshal(map[string]any{"method": "external.confirm_audience", "request_id": id, "params": map[string]any{"provider": "mattermost", "agent_key": w.AgentID, "accounts": people, "tool_recipients": bots}})
	if err != nil {
		return nil, denied
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(data))
	if err != nil {
		return nil, denied
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	trace := traceFrom(ctx)
	response, err := accountDirectoryHTTP.Do(req)
	if err != nil {
		trace.providerFailure(0)
		return nil, denied
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	if err != nil || response.StatusCode != http.StatusOK || len(raw) > 4096 {
		trace.providerFailure(response.StatusCode)
		return nil, denied
	}
	chosen, err := grantedTools(raw, id)
	if err != nil {
		trace.providerFailure(response.StatusCode)
	} else {
		trace.log("provider", "seen", "tools_resolved")
	}
	return chosen, err
}

func grantedTools(raw []byte, id string) ([]string, error) {
	denied := errors.New("invalid participant tool decision")
	var message struct {
		ID     string          `json:"request_id"`
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	var result struct {
		Services []string `json:"services"`
	}
	if json.Unmarshal(raw, &message) != nil || message.ID != id || !message.OK {
		return nil, denied
	}
	if _, ok := exactFields(raw, "request_id", "ok", "result"); !ok {
		return nil, denied
	}
	if _, ok := exactFields(message.Result, "services"); !ok {
		return nil, denied
	}
	if json.Unmarshal(message.Result, &result) != nil || result.Services == nil {
		return nil, denied
	}
	var chosen []string
	for i, name := range result.Services {
		if !config.ValidService(name) || slices.Contains(result.Services[:i], name) {
			return nil, denied
		}
		chosen = append(chosen, name)
	}
	slices.Sort(chosen)
	return chosen, nil
}

// Only a code granted by Provider can add a service. Core tells us which
// services actually exist in this installation, without granting any rights.
func (e *Engine) installedTools(ctx context.Context, w config.Workflow, roster []string) ([]string, error) {
	chosen, err := participantTools(ctx, w, roster)
	if err != nil || len(chosen) == 0 {
		return chosen, err
	}
	catalog, ok := e.API.(interface {
		ServiceCatalog(context.Context) ([]api.Service, error)
	})
	var entries []api.Service
	if ok {
		entries, err = catalog.ServiceCatalog(ctx)
	}
	trace := traceFrom(ctx)
	if err != nil || entries == nil {
		trace.log("route", "failed", "service_catalog_unavailable")
		return nil, errors.New("installed services unavailable")
	}
	tools, missing := installedGrants(chosen, entries)
	if missing {
		trace.log("route", "skipped", "tool_not_installed")
	}
	return tools, nil
}

func installedGrants(grants []string, catalog []api.Service) ([]string, bool) {
	var tools []string
	missing := false
	for _, name := range grants {
		if slices.ContainsFunc(catalog, func(s api.Service) bool { return s.Code == name }) {
			tools = append(tools, name)
		} else {
			missing = true
		}
	}
	return tools, missing
}

// Keep the grant independent of the frozen session's service list so that
// the pre-submit check compares the same roster decision on both passes.
func withGrantedServices(base, grants []string) []string {
	services := slices.Clone(base)
	for _, name := range grants {
		if !slices.Contains(services, name) {
			services = append(services, name)
		}
	}
	return services
}
