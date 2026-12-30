package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/transition"
)

// This signal requires either a valid negative result or an authenticated
// directory refusal correlated with this request. A bare 403 is insufficient.
var errObservedDenial = errors.New("confirmed audience refusal")

func directoryRefusal(response *http.Response, id string) bool {
	if response.StatusCode != http.StatusForbidden {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	if err != nil || len(raw) > 4096 {
		return false
	}
	fields, ok := exactFields(raw, "request_id", "ok", "error")
	var got string
	if !ok || string(fields["ok"]) != "false" || json.Unmarshal(fields["request_id"], &got) != nil || got != id {
		return false
	}
	detail, ok := exactFields(fields["error"], "code")
	return ok && string(detail["code"]) == `"agent_access_denied"`
}

// The transport observes the membership. The trusted account directory checks
// the expected human mapping and agent grants without returning any card data.
func confirmAccountCards(ctx context.Context, access *config.Access, roster []string) error {
	if !access.VerifyAccountCards {
		return nil
	}
	denied := errors.New("account directory did not confirm this audience")
	agent, ok := access.ScopeContext["agent_id"].(string)
	if !ok || agent == "" {
		return denied
	}
	resolved, err := resolveLiveHumans(ctx, *access, roster)
	if err != nil {
		return err
	}
	access = &resolved
	accounts := map[string]config.SubjectID{}
	for _, id := range roster {
		if id == access.BotID {
			continue
		}
		if access.ReceiveOnly(id) {
			continue
		}
		mapped, ok := access.IdentityProjection.Subjects[id]
		if !ok {
			return denied
		}
		accounts[id] = mapped
	}
	if len(accounts) == 0 {
		return denied
	}
	return confirmDirectory(ctx, "external.confirm_audience", map[string]any{"provider": "mattermost", "agent_key": agent, "accounts": accounts})
}

// Configuration is not proof that a receive-only bot is still registered and
// authorized. This separate capability must be supported by the trusted Provider.
func confirmBotRecipients(ctx context.Context, access *config.Access, roster []string) error {
	if access == nil || len(access.BotRecipients) == 0 {
		return nil
	}
	if err := access.Validate(); err != nil {
		return err
	}
	bots := map[string]botOwnership{}
	for _, id := range roster {
		if bot := access.RegisteredBot(id); bot != nil {
			bots[id] = botOwnership{bot.BotID, bot.OwnerUserID}
		}
	}
	if len(bots) == 0 {
		return nil
	}
	return confirmDirectory(ctx, "external.confirm_bot_audience", map[string]any{"provider": "mattermost", "agent_key": access.ScopeContext["agent_id"], "bots": bots})
}

func callDirectory(ctx context.Context, id, method string, params any) ([]byte, error) {
	denied := errors.New("account directory did not confirm this audience")
	address, err := accountDirectoryURL(sharedProviderDirectory)
	token := os.Getenv("ORPHEUS_ACCOUNT_DIRECTORY_TOKEN")
	if err != nil || len(token) < 32 || strings.ContainsAny(token, "\r\n") {
		return nil, denied
	}

	data, err := json.Marshal(map[string]any{"request_id": id, "method": method, "params": params})
	if err != nil {
		return nil, denied
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(data))
	if err != nil {
		return nil, denied
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	trace, _ := ctx.Value(directoryProbeKey{}).(string)
	if trace != "" {
		req.Header.Set(directoryProbeHeader, trace)
		directoryEvent(trace, id, "rpc", "")
	}
	request := traceFrom(ctx)
	response, err := accountDirectoryHTTP.Do(req)
	if err != nil {
		request.providerFailure(0)
		return nil, denied
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		if (method == "external.confirm_audience" || method == "external.confirm_bot_audience") && directoryRefusal(response, id) {
			if _, reviewed := ctx.(transition.Read); reviewed && method == "external.confirm_audience" {
				return nil, errors.Join(errReaderMismatch, errObservedDenial)
			}
			return nil, errObservedDenial
		}
		request.providerFailure(response.StatusCode)
		return nil, denied
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	if err != nil || len(body) > 4096 {
		request.providerFailure(response.StatusCode)
		return nil, denied
	}
	return body, nil
}

func confirmDirectory(ctx context.Context, method string, params any) error {
	denied := errors.New("account directory did not confirm this audience")
	id := uuid.NewString()
	body, err := callDirectory(ctx, id, method, params)
	if err != nil {
		return err
	}
	request := traceFrom(ctx)
	trace, _ := ctx.Value(directoryProbeKey{}).(string)
	confirmed, valid := directoryDecision(body, id)
	if !valid {
		request.providerFailure(http.StatusOK)
		return denied
	}
	kind := "audience"
	if method == "external.confirm_bot_audience" {
		kind = "bot_audience"
	}
	if !confirmed {
		request.log("provider", "denied", kind)
		directoryEvent(trace, id, "decision", "deny")
		if _, reviewed := ctx.(transition.Read); reviewed && method == "external.confirm_audience" {
			return errors.Join(errReaderMismatch, errObservedDenial)
		}
		return errors.Join(denied, errObservedDenial)
	}
	request.log("provider", "allowed", kind)
	directoryEvent(trace, id, "decision", "allow")
	return nil
}

var accountDirectoryHTTP = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{Transport: transport, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}()
