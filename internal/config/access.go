package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Access maps confirmed source identities into an integration's service context.
// The provider owns the meaning of fields and mapped identities.
type Access struct {
	// Only a validated corporate participant workflow can start without
	// account mappings. The directory supplies them for each observed audience.
	participants         bool
	OrdinaryAgentUse     bool `yaml:"ordinary_agent_use,omitempty" json:"ordinary_agent_use,omitempty"`
	VerifyAccountCards   bool `yaml:"verify_account_cards,omitempty" json:"verify_account_cards,omitempty"`
	LocalProviderContext bool `yaml:"local_provider_context,omitempty" json:"local_provider_context,omitempty"`
	// ContinueThreadSessions lets a local-provider binding continue its thread
	// session. Admission, input projection and the core's scope check still run
	// for every mention; a changed scope starts a clean session.
	ContinueThreadSessions bool `yaml:"continue_thread_sessions,omitempty" json:"continue_thread_sessions,omitempty"`
	LocalFiles             bool `yaml:"local_files,omitempty" json:"local_files,omitempty"`
	// LocalFilesOriginal accepts the relay's verified original documents under the
	// agent's file names instead of text derivatives. Choose it only for a relay
	// that validates formats itself and for audiences entitled to the full files.
	LocalFilesOriginal bool `yaml:"local_files_original,omitempty" json:"local_files_original,omitempty"`
	ChannelOnly        bool `yaml:"channel_only,omitempty" json:"channel_only,omitempty"`
	ConnectorInput     bool `yaml:"connector_input,omitempty" json:"connector_input,omitempty"`
	LocalServices      bool `yaml:"local_services,omitempty" json:"local_services,omitempty"`
	// ServiceRecipient is a second trusted bot of this service. It has no
	// employee identity and cannot supply input or grant a tool.
	ServiceRecipient   string             `yaml:"service_recipient,omitempty" json:"service_recipient,omitempty"`
	Peer               *PeerRecipient     `yaml:"peer_recipient,omitempty" json:"peer_recipient,omitempty"`
	BotRecipients      []BotRecipient     `yaml:"bot_recipients,omitempty" json:"bot_recipients,omitempty"`
	Namespace          string             `yaml:"namespace" json:"namespace"`
	BotID              string             `yaml:"bot_id" json:"bot_id"`
	ScopeContext       map[string]any     `yaml:"scope_context" json:"scope_context"`
	IdentityProjection IdentityProjection `yaml:"identity_projection" json:"identity_projection"`
}

// LocalPolicy keeps input processing and authorization on the connector host.
// LocalServices explicitly permits selected services without a transport token.
func (a *Access) LocalPolicy() bool {
	return a != nil && (a.ChannelOnly || a.LocalServices)
}

// MultipleRuns reports whether a new session may continue with later runs.
func (a *Access) MultipleRuns() bool {
	return !a.LocalPolicy() || a.ContinueThreadSessions
}

// PeerRecipient names a mandatory bot that can see the channel but cannot author inputs.
// Field carries its observed source identity to the service authorizing this exact binding.
type PeerRecipient struct {
	BotID       SubjectID `yaml:"bot_id,omitempty" json:"bot_id,omitzero"`
	OwnerUserID SubjectID `yaml:"owner_user_id,omitempty" json:"owner_user_id,omitzero"`
	ID          string    `yaml:"id" json:"id"`
	Field       string    `yaml:"field" json:"field"`
}

// BotRecipient is an operator-confirmed immutable source-to-registration binding.
// Core rechecks the registered bot's active state and owner before granting access.
type BotRecipient struct {
	ID          string    `yaml:"id" json:"id"`
	BotID       SubjectID `yaml:"bot_id" json:"bot_id"`
	OwnerUserID SubjectID `yaml:"owner_user_id" json:"owner_user_id"`
}

func (a *Access) RegisteredBot(id string) *BotRecipient {
	if a != nil {
		for i := range a.BotRecipients {
			if a.BotRecipients[i].ID == id {
				return &a.BotRecipients[i]
			}
		}
	}
	return nil
}

func (a *Access) IsServiceRecipient(id string) bool {
	return a != nil && a.ServiceRecipient != "" && a.ServiceRecipient == id
}

func (a *Access) ReceiveOnly(id string) bool {
	return a != nil && (a.IsServiceRecipient(id) || a.Peer != nil && a.Peer.ID == id || a.RegisteredBot(id) != nil)
}

type IdentityProjection struct {
	ActorField     string               `yaml:"actor_field" json:"actor_field"`
	AudienceField  string               `yaml:"audience_field" json:"audience_field"`
	BotOwnersField string               `yaml:"bot_owners_field,omitempty" json:"bot_owners_field,omitempty"`
	Subjects       map[string]SubjectID `yaml:"subjects" json:"subjects"`
}

// SubjectID preserves a configured string or decimal integer without float64
// conversion. Integer values are bounded by length, not a service's ID range.
type SubjectID json.RawMessage

var integerIDPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)

func (id SubjectID) MarshalJSON() ([]byte, error) {
	if len(id) == 0 || len(id) > 1024 {
		return nil, errors.New("invalid mapped identity")
	}
	if id[0] == '"' {
		var value string
		if json.Unmarshal(id, &value) != nil || len(value) > 128 || strings.TrimSpace(value) == "" || strings.ContainsRune(value, 0) {
			return nil, errors.New("invalid mapped string identity")
		}
		return json.Marshal(value)
	}
	if len(id) > 128 || !integerIDPattern.Match(id) {
		return nil, errors.New("mapped identity must be a string or integer")
	}
	if string(id) == "-0" {
		return []byte("0"), nil
	}
	return id, nil
}

func (id *SubjectID) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return errors.New("mapped identity must be a scalar")
	}
	var raw []byte
	switch node.Tag {
	case "!!str":
		raw, _ = json.Marshal(node.Value)
	case "!!int":
		raw = []byte(node.Value)
	default:
		return errors.New("mapped identity must be a string or decimal integer")
	}
	canonical, err := SubjectID(raw).MarshalJSON()
	if err != nil {
		return err
	}
	*id = SubjectID(canonical)
	return nil
}

func (a Access) Validate() error {
	if len(a.BotRecipients) > 0 && a.ScopeContext["agent_id"] == "counsel" {
		if a.ServiceRecipient == "" || len(a.BotRecipients) != 1 || a.IdentityProjection.BotOwnersField != "reader_bot_owners" || a.BotRecipients[0].ID == a.ServiceRecipient {
			return errors.New("the Counsel workflow requires a distinct registered reader and service recipient")
		}
		bot := a.BotRecipients[0]
		for _, raw := range []SubjectID{bot.BotID, bot.OwnerUserID} {
			if n, err := strconv.ParseInt(string(raw), 10, 64); err != nil || n < 1 || strconv.FormatInt(n, 10) != string(raw) {
				return errors.New("the Counsel workflow requires positive numeric bot and owner IDs")
			}
		}
	}
	if id := a.ServiceRecipient; id != "" {
		_, mapped := a.IdentityProjection.Subjects[id]
		if !a.participants || !a.ConnectorInput || !a.VerifyAccountCards || !a.LocalFiles || a.LocalPolicy() ||
			!ValidID(id) || a.BotID == id || mapped || a.Peer != nil || len(a.BotRecipients) > 0 && a.ScopeContext["agent_id"] != "counsel" {
			return errors.New("service recipient requires separate verified participant input")
		}
	}
	if a.OrdinaryAgentUse {
		if !a.ChannelOnly || !accessNamePattern.MatchString(a.Namespace) || !ValidID(a.BotID) ||
			a.Peer != nil || a.LocalFiles || a.LocalFilesOriginal || a.LocalServices || a.LocalProviderContext || a.ContinueThreadSessions || a.VerifyAccountCards ||
			len(a.ScopeContext) != 0 || a.IdentityProjection.ActorField != "" || a.IdentityProjection.AudienceField != "" || len(a.IdentityProjection.Subjects) != 0 {
			return errors.New("ordinary agent use requires only an isolated transport namespace and its own bot")
		}
		return nil
	}
	if a.LocalProviderContext {
		space, ok := a.ScopeContext["policy_space_id"].(string)
		if !a.LocalServices || a.ChannelOnly || a.Peer == nil || !ok || !strings.HasSuffix(space, "."+a.Peer.ID) {
			return errors.New("local provider context requires a registered space pinned to the verified peer")
		}
	}
	if a.ContinueThreadSessions && !a.LocalProviderContext {
		// Local file export stays per run: the pinned prepare hook moves earlier
		// results out of the exporter's folder before each run of a continued sandbox.
		return errors.New("thread session continuation requires local provider context")
	}
	if a.LocalFilesOriginal && !a.LocalFiles {
		return errors.New("original local files require local files")
	}
	if a.LocalFiles && !a.LocalServices && !a.ConnectorInput {
		return errors.New("local files require local services")
	}
	if !accessNamePattern.MatchString(a.Namespace) || !ValidID(a.BotID) || a.ScopeContext == nil {
		return errors.New("invalid protected workflow binding")
	}
	p := a.IdentityProjection
	if !envPattern.MatchString(p.ActorField) || !envPattern.MatchString(p.AudienceField) || len(p.ActorField) > 128 || len(p.AudienceField) > 128 || p.ActorField == p.AudienceField {
		return errors.New("invalid identity projection fields")
	}
	if _, exists := a.ScopeContext[p.ActorField]; exists {
		return errors.New("actor field overlaps static context")
	}
	if _, exists := a.ScopeContext[p.AudienceField]; exists {
		return errors.New("audience field overlaps static context")
	}
	if peer := a.Peer; peer != nil {
		if (len(peer.BotID) == 0) != (len(peer.OwnerUserID) == 0) {
			return errors.New("peer registration requires both bot and owner identity")
		}
		if len(peer.BotID) > 0 {
			if _, err := peer.BotID.MarshalJSON(); err != nil {
				return err
			}
			if _, err := peer.OwnerUserID.MarshalJSON(); err != nil {
				return err
			}
		}
		_, mapped := p.Subjects[peer.ID]
		_, overlaps := a.ScopeContext[peer.Field]
		if !ValidID(peer.ID) || peer.ID == a.BotID || mapped || !envPattern.MatchString(peer.Field) || len(peer.Field) > 128 || peer.Field == p.ActorField || peer.Field == p.AudienceField || overlaps {
			return errors.New("invalid protected peer recipient")
		}
	}
	if len(a.BotRecipients) == 0 && p.BotOwnersField != "" {
		return errors.New("bot ownership projection requires registered recipients")
	}
	if len(a.BotRecipients) > 0 {
		agent, ok := a.ScopeContext["agent_id"].(string)
		_, overlaps := a.ScopeContext[p.BotOwnersField]
		if !a.VerifyAccountCards || a.Peer != nil || a.LocalPolicy() || a.LocalProviderContext || !ok || strings.TrimSpace(agent) == "" || len(a.BotRecipients) > 1000 {
			return errors.New("registered bot recipients require confirmed corporate account cards")
		}
		if !envPattern.MatchString(p.BotOwnersField) || len(p.BotOwnersField) > 128 || p.BotOwnersField == p.ActorField || p.BotOwnersField == p.AudienceField || overlaps {
			return errors.New("invalid bot ownership projection field")
		}
		sources, registrations := map[string]bool{}, map[string]bool{}
		for _, bot := range a.BotRecipients {
			_, mapped := p.Subjects[bot.ID]
			if !ValidID(bot.ID) || bot.ID == a.BotID || mapped || sources[bot.ID] {
				return errors.New("invalid or duplicate bot source identity")
			}
			raw, err := bot.BotID.MarshalJSON()
			if err != nil || registrations[strings.Trim(string(raw), "\"")] {
				return errors.New("invalid or duplicate bot registration")
			}
			if _, err := bot.OwnerUserID.MarshalJSON(); err != nil {
				return err
			}
			sources[bot.ID], registrations[strings.Trim(string(raw), "\"")] = true, true
		}
	}
	raw, err := json.Marshal(a.ScopeContext)
	if err != nil || len(raw) > 16<<10 || len(a.ScopeContext) > 64 {
		return errors.New("invalid static service context")
	}
	if !a.participants && len(p.Subjects) == 0 || len(p.Subjects) > 4096 {
		return errors.New("invalid identity mapping size")
	}
	seen := make(map[string]bool, len(p.Subjects))
	for source, id := range p.Subjects {
		if !ValidID(source) || source == a.BotID {
			return errors.New("invalid mapped source identity")
		}
		value, err := id.MarshalJSON()
		if err != nil || seen[string(value)] {
			return errors.New("invalid or duplicate mapped identity")
		}
		seen[string(value)] = true
	}
	return nil
}

// Digest binds recovered transport proof to the exact projection configuration.
// Workflow revisions already include this configuration and rotate on changes.
func (a Access) Digest() (string, error) {
	if err := a.Validate(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}
