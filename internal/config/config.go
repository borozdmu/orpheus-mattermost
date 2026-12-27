// Package config loads immutable workflow definitions and routing policy.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/sandbox"
	"github.com/orpheus-agents/orpheus/agentcontract"
	"gopkg.in/yaml.v3"
)

type Duration time.Duration

func (d *Duration) UnmarshalText(b []byte) error {
	value, err := time.ParseDuration(string(b))
	*d = Duration(value)
	return err
}
func (d Duration) Value() time.Duration { return time.Duration(d) }

type Endpoint struct {
	BaseURL  string `yaml:"base_url"`
	TokenEnv string `yaml:"token_env"`
}
type Files struct {
	MaxPerPost     int   `yaml:"max_per_post" json:"max_per_post"`
	MaxFileBytes   int64 `yaml:"max_file_bytes" json:"max_file_bytes"`
	MaxImageBytes  int64 `yaml:"max_image_bytes" json:"max_image_bytes"`
	MaxBatchBytes  int64 `yaml:"max_batch_bytes" json:"max_batch_bytes"`
	MaxOutputFiles int   `yaml:"max_output_files" json:"max_output_files"`
	MaxOutputBytes int64 `yaml:"max_output_bytes" json:"max_output_bytes"`
}
type Links struct {
	Enabled  *bool `yaml:"enabled"`
	MaxLinks int   `yaml:"max_links"`
	MaxPosts int   `yaml:"max_posts"`
}

type HistoryFilePolicy struct {
	PolicySpace   string `yaml:"policy_space_id" json:"policy_space_id"`
	VerifiedCards bool   `yaml:"verify_account_cards" json:"verify_account_cards"`
}

type Workflow struct {
	HistoryFilePolicy    *HistoryFilePolicy    `yaml:"history_file_policy" json:"history_file_policy,omitzero"`
	ParticipantTools     []string              `yaml:"participant_tools" json:"participant_tools,omitzero"`
	ParticipantModels    bool                  `yaml:"participant_models" json:"participant_models,omitzero"`
	ParticipantRouting   bool                  `yaml:"participant_routing" json:"participant_routing,omitzero"`
	HistoryNamespaces    []string              `yaml:"history_namespaces" json:"history_namespaces,omitzero"`
	Memory               bool                  `yaml:"memory" json:"memory,omitzero"`
	MemorySharedServices []string              `yaml:"memory_shared_services" json:"memory_shared_services,omitzero"`
	MemorySharedRevision string                `yaml:"memory_shared_revision" json:"memory_shared_revision,omitzero"`
	PublicTeamAudience   bool                  `yaml:"public_team_audience" json:"public_team_audience,omitzero"`
	Modes                map[string]ChatMode   `yaml:"modes" json:"modes,omitzero"`
	AgentID              string                `yaml:"agent_id" json:"agent_id,omitzero"`
	ChatAccess           map[string]ChatAccess `yaml:"chat_access" json:"chat_access,omitzero"`
	// LocalBeforeRunPython is trusted administrator code, never message content.
	LocalBeforeRunPython string `yaml:"local_before_run_python" json:"local_before_run_python,omitzero"`

	SkillBundleSHA256          string   `yaml:"skill_bundle_sha256" json:"-"`
	CompatibleSandboxTemplates []string `yaml:"compatible_sandbox_templates" json:"-"`
	skillRevisions             map[string]skillRevision

	TranscribeVoice bool `yaml:"transcribe_voice" json:"transcribe_voice,omitzero"`

	DeferredRoots       []string             `yaml:"deferred_root_sha256" json:"-"`
	AdmitFrom           time.Time            `yaml:"admit_from" json:"-"`
	AdmissionCheckpoint *AdmissionCheckpoint `yaml:"admission_checkpoint" json:"admission_checkpoint,omitzero"`

	Access                         *Access   `yaml:"access_context" json:"access_context,omitzero"`
	Mattermost                     Endpoint  `yaml:"mattermost"`
	ID                             string    `yaml:"id"`
	Revision                       string    `yaml:"revision"`
	ReconcileFrom                  string    `yaml:"reconcile_from"`
	Profile                        string    `yaml:"profile"`
	SandboxTemplate                string    `yaml:"sandbox_template"`
	EnvFrom                        []string  `yaml:"env_from" json:"env_from,omitzero"`
	Services                       []string  `yaml:"services" json:"services,omitzero"`
	StartOnMention                 *bool     `yaml:"start_on_mention"`
	RetryThreadAccess              bool      `yaml:"retry_thread_access" json:"-"`
	AutoContinueSingleHumanThreads *bool     `yaml:"auto_continue_single_human_threads" json:"-"`
	DirectMessages                 bool      `yaml:"direct_messages"`
	PrivateChannels                bool      `yaml:"private_channels"`
	GroupMessages                  bool      `yaml:"group_messages"`
	SendCommentary                 *bool     `yaml:"send_commentary_messages"`
	Draining                       bool      `yaml:"draining"`
	IncludeIDs                     []string  `yaml:"include_ids"`
	ExcludeIDs                     []string  `yaml:"exclude_ids"`
	TriggerBotIDs                  []string  `yaml:"trigger_bot_ids"`
	MessageBatchWindow             Duration  `yaml:"message_batch_window"`
	PollInterval                   Duration  `yaml:"poll_interval"`
	FullReconcileInterval          Duration  `yaml:"full_reconcile_interval"`
	MaxConcurrentRuns              int       `yaml:"max_concurrent_runs"`
	RunTimeoutSeconds              int       `yaml:"run_timeout_seconds"`
	HookTimeoutSeconds             int       `yaml:"hook_timeout_seconds"`
	MaxSessionTokens               int64     `yaml:"max_session_tokens"`
	MaxPostChars                   int       `yaml:"max_post_chars"`
	InitialContextTokens           int       `yaml:"initial_context_token_budget"`
	Files                          Files     `yaml:"files"`
	Links                          Links     `yaml:"link_expansion"`
	Instructions                   string    `yaml:"-"`
	Since                          time.Time `yaml:"-"`
	alternatePublicRevision        string
	previousFileRevision           string
	pairedFileRevision             string
	recoveryRevision               string
	EffectiveRevision              string `yaml:"-"`
	triggerNames                   triggerNameMatcher
}

func (w Workflow) OrdinaryUse() bool { return w.Access != nil && w.Access.OrdinaryAgentUse }

type Config struct {
	Transcription                  Transcription
	KeepUnroutedPrivateMemberships bool
	AccessNoticesFrom              time.Time
	AccessNoticeService            string

	AgentBoxAPIURL     string
	Orpheus            Endpoint
	Workflows          []Workflow
	WorkflowsDir       string
	Listen             string
	MaxRequestBytes    int
	MaxParallelThreads int
	HTTPTimeout        Duration
	AutoContinueFrom   time.Time
}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,79}$`)
var accessNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:_.-]{0,127}$`)
var envPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var servicePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
var idPattern = regexp.MustCompile(`^[a-z0-9]{26}$`)

func ValidID(id string) bool { return idPattern.MatchString(id) }

func ValidService(code string) bool { return servicePattern.MatchString(code) }

// Load reads process settings from ENV and all workflow Markdown files atomically.
// Secrets are resolved only when constructing clients, so validate remains offline.
func Load() (Config, error) {
	return load(os.LookupEnv)
}
func load(lookup func(string) (string, bool)) (Config, error) {
	value := func(key, fallback string) string {
		if v, ok := lookup(key); ok {
			return v
		}
		return fallback
	}
	cfg := Config{
		AgentBoxAPIURL: value("AGENTBOX_API_URL", ""),
		Orpheus:        Endpoint{BaseURL: value("ORPHEUS_BASE_URL", ""), TokenEnv: "ORPHEUS_API_KEY"},
		WorkflowsDir:   value("WORKFLOWS_DIR", "workflows"),
		Listen:         value("LISTEN_ADDR", ":8080"),
	}
	if strings.TrimSpace(cfg.WorkflowsDir) == "" || strings.TrimSpace(cfg.Listen) == "" {
		return Config{}, errors.New("WORKFLOWS_DIR and LISTEN_ADDR must not be empty")
	}
	for key, dst := range map[string]*int{"MAX_REQUEST_BYTES": &cfg.MaxRequestBytes, "MAX_PARALLEL_THREADS": &cfg.MaxParallelThreads} {
		fallback := "8"
		if key == "MAX_REQUEST_BYTES" {
			fallback = "1048576"
		}
		n, err := strconv.Atoi(value(key, fallback))
		if err != nil {
			return Config{}, fmt.Errorf("%s must be an integer", key)
		}
		*dst = n
	}
	if err := cfg.HTTPTimeout.UnmarshalText([]byte(value("HTTP_TIMEOUT", "30s"))); err != nil {
		return Config{}, errors.New("HTTP_TIMEOUT must be a duration")
	}
	var err error
	leaveUnrouted, err := strconv.ParseBool(value("MATTERMOST_LEAVE_UNROUTED_PRIVATE_CHANNELS", "true"))
	if err != nil {
		return Config{}, errors.New("MATTERMOST_LEAVE_UNROUTED_PRIVATE_CHANNELS must be a boolean")
	}
	cfg.KeepUnroutedPrivateMemberships = !leaveUnrouted
	cfg.AccessNoticeService = value("MATTERMOST_ACCESS_NOTICE_SERVICE", "")
	if cfg.AccessNoticeService != "" && !accessNamePattern.MatchString(cfg.AccessNoticeService) {
		return Config{}, errors.New("MATTERMOST_ACCESS_NOTICE_SERVICE must be a short plain service name")
	}
	if from := value("MATTERMOST_ACCESS_NOTICES_FROM", ""); from != "" {
		cfg.AccessNoticesFrom, err = time.Parse(time.RFC3339Nano, from)
		if err != nil || cfg.AccessNoticesFrom.IsZero() {
			return Config{}, errors.New("MATTERMOST_ACCESS_NOTICES_FROM must be an RFC3339 timestamp")
		}
	}
	if raw := value("AUTO_CONTINUE_FROM", ""); raw != "" {
		cfg.AutoContinueFrom, err = time.Parse(time.RFC3339, raw)
		if err != nil || cfg.AutoContinueFrom.Location() != time.UTC {
			return Config{}, errors.New("AUTO_CONTINUE_FROM must be fixed RFC3339 UTC")
		}
	}
	cfg.Transcription, err = loadTranscription(func(key string) string { return value(key, "") })
	if err != nil {
		return Config{}, err
	}
	entries, err := os.ReadDir(cfg.WorkflowsDir)
	if err != nil {
		return Config{}, fmt.Errorf("read workflows directory: %w", err)
	}
	// ReadDir sorts by filename; hidden files, editor backups and subdirectories are ignored.
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "#") || strings.ToLower(filepath.Ext(name)) != ".md" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(cfg.WorkflowsDir, name))
		if err != nil {
			return Config{}, fmt.Errorf("read workflow %s: %w", name, err)
		}
		raw, err = agentcontract.ResolveRole(raw, cfg.WorkflowsDir)
		if err != nil {
			return Config{}, err
		}
		w, err := parseWorkflow(raw)
		if err != nil {
			return Config{}, fmt.Errorf("workflow %s: %w", name, err)
		}
		cfg.Workflows = append(cfg.Workflows, w)
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
func parseWorkflow(raw []byte) (Workflow, error) {
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	if strings.TrimSpace(lines[0]) != "---" {
		return Workflow{}, errors.New("YAML front matter is required")
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "---" {
			continue
		}
		var front struct {
			Workflow         `yaml:",inline"`
			TriggerNames     yaml.Node `yaml:"trigger_names"`
			TriggerNameRegex yaml.Node `yaml:"trigger_name_regex"`
		}
		decoder := yaml.NewDecoder(strings.NewReader(strings.Join(lines[1:i], "\n")))
		decoder.KnownFields(true)
		if err := decoder.Decode(&front); err != nil {
			// Do not include YAML values: malformed deployment files can contain secrets.
			return Workflow{}, errors.New("invalid YAML front matter (unknown field, duplicate key or invalid type)")
		}
		var extra any
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			return Workflow{}, errors.New("front matter must contain exactly one YAML document")
		}
		w := front.Workflow
		var err error
		w.triggerNames, err = parseTriggerNames(front.TriggerNames, front.TriggerNameRegex)
		if err != nil {
			return Workflow{}, err
		}
		w.Instructions = strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
		return w, nil
	}
	return Workflow{}, errors.New("YAML front matter is not closed")
}
func validURL(raw string) bool {
	u, e := url.Parse(raw)
	return e == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}
func (c *Config) validate() error {
	if err := ValidateStateRefs(c.Workflows); err != nil {
		return err
	}
	_, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return errors.New("LISTEN_ADDR must be a host:port address")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("LISTEN_ADDR must contain a valid TCP port")
	}
	if !validURL(c.Orpheus.BaseURL) {
		return errors.New("API URLs must be absolute HTTP(S) URLs without credentials, query or fragment")
	}
	if c.AgentBoxAPIURL != "" && !validURL(c.AgentBoxAPIURL) {
		return errors.New("invalid AgentBox API URL")
	}
	if c.MaxRequestBytes < 4096 || c.MaxRequestBytes > 1<<20 || c.MaxParallelThreads < 1 || c.MaxParallelThreads > 128 || c.HTTPTimeout.Value() < time.Second {
		return errors.New("invalid request, concurrency or timeout limits")
	}
	if len(c.Workflows) == 0 {
		return errors.New("at least one workflow is required")
	}
	ids := map[string]bool{}
	for i := range c.Workflows {
		w := &c.Workflows[i]
		if w.TranscribeVoice && (w.Access.LocalPolicy() || c.Transcription.URL == "") {
			return errors.New("voice workflows require transcription settings; local-policy input is owned by its local processor")
		}
		if !validURL(w.Mattermost.BaseURL) || !envPattern.MatchString(w.Mattermost.TokenEnv) {
			return fmt.Errorf("workflow %s: mattermost.base_url and token_env are required", w.ID)
		}
		u, _ := url.Parse(w.Mattermost.BaseURL)
		u.Host = strings.ToLower(u.Host)
		w.Mattermost.BaseURL = strings.TrimRight(u.String(), "/")
		if !namePattern.MatchString(w.ID) || ids[w.ID] || strings.TrimSpace(w.Revision) == "" || w.Profile == "" || w.SandboxTemplate == "" {
			return fmt.Errorf("workflow %d: invalid identity, revision, profile or template", i)
		}
		if err := w.validateSkillBundle(); err != nil {
			return fmt.Errorf("workflow %s: %w", w.ID, err)
		}
		ids[w.ID] = true
		for i, tool := range w.ParticipantTools {
			if !w.ParticipantRouting || !namePattern.MatchString(tool) || slices.Contains(w.Services, tool) || slices.Contains(w.ParticipantTools[:i], tool) {
				return errors.New("participant tools require a disjoint verified service catalog")
			}
		}
		if w.ParticipantModels && !w.ParticipantRouting {
			return errors.New("participant models require verified participant routing")
		}
		if w.ParticipantRouting {
			a := w.Access
			if len(w.IncludeIDs)+len(w.ExcludeIDs)+len(w.ChatAccess)+len(w.Modes) != 0 ||
				!namePattern.MatchString(w.AgentID) || a == nil || !a.VerifyAccountCards || a.LocalPolicy() || a.Peer != nil ||
				a.ScopeContext["agent_id"] != w.AgentID || len(a.ScopeContext) != 2 || len(a.IdentityProjection.Subjects) != 0 ||
				w.AdmissionCheckpoint != nil || len(w.EnvFrom) != 0 {
				return errors.New("participant routing requires a verified corporate agent without fixed channels or identities")
			}
			if space, ok := a.ScopeContext["policy_space_id"].(string); !ok || space == "" {
				return errors.New("participant policy space required")
			}
			template := *a
			template.IdentityProjection.Subjects = map[string]SubjectID{}
			template.participants = true
			w.Access = &template
		}
		if len(w.ChatAccess) > 0 {
			if w.AgentID == "" || w.Access != nil || len(w.ChatAccess) != len(w.IncludeIDs) {
				return errors.New("invalid corporate chat registry")
			}
			for _, chat := range w.IncludeIDs {
				if w.ChatAccess[chat].Deny {
					continue
				}
				child, err := w.ForChat(chat)
				if err != nil {
					return err
				}
				cc := *c
				cc.Workflows = []Workflow{child}
				if err = cc.validate(); err != nil {
					return err
				}
			}
		}
		envNames := make(map[string]bool, len(w.EnvFrom))
		for _, name := range w.EnvFrom {
			if !envPattern.MatchString(name) || envNames[name] {
				return fmt.Errorf("workflow %s: env_from must contain unique environment variable names", w.ID)
			}
			envNames[name] = true
		}
		slices.Sort(w.EnvFrom)
		services := make(map[string]bool, len(w.Services))
		for _, code := range w.Services {
			if !servicePattern.MatchString(code) || services[code] {
				return fmt.Errorf("workflow %s: services must contain unique service codes", w.ID)
			}
			services[code] = true
		}
		if len(w.Services) == 0 {
			w.Services = nil
		}
		slices.Sort(w.Services)
		since, err := time.Parse(time.RFC3339, w.ReconcileFrom)
		if err != nil || since.Location() != time.UTC {
			return fmt.Errorf("workflow %s: reconcile_from must be fixed RFC3339 UTC", w.ID)
		}
		w.Since = since
		if !w.AdmitFrom.IsZero() && (!w.ParticipantRouting || w.AdmitFrom.Location() != time.UTC ||
			w.AdmitFrom.Before(since) || w.AdmitFrom.Nanosecond()%1000000 != 0) {
			return fmt.Errorf("workflow %s: admit_from needs participant routing and UTC milliseconds at or after reconcile_from", w.ID)
		}
		for i, digest := range w.DeferredRoots {
			digestBytes, decodeErr := hex.DecodeString(digest)
			if decodeErr != nil || len(digestBytes) != sha256.Size || digest != strings.ToLower(digest) || slices.Contains(w.DeferredRoots[:i], digest) || !w.ParticipantRouting || !w.PrivateChannels || w.Access == nil || !w.Access.VerifyAccountCards {
				return errors.New("invalid deferred root binding")
			}
		}
		for _, list := range [][]string{w.IncludeIDs, w.ExcludeIDs, w.TriggerBotIDs} {
			for _, id := range list {
				if !ValidID(id) {
					return fmt.Errorf("workflow %s: invalid channel/bot ID", w.ID)
				}
			}
		}
		if w.StartOnMention == nil {
			w.StartOnMention = new(true)
		}
		if w.AutoContinueSingleHumanThreads == nil {
			w.AutoContinueSingleHumanThreads = new(false)
		}
		if *w.AutoContinueSingleHumanThreads && c.AutoContinueFrom.IsZero() {
			return fmt.Errorf("workflow %s: AUTO_CONTINUE_FROM is required when auto_continue_single_human_threads is enabled", w.ID)
		}
		if w.SendCommentary == nil {
			w.SendCommentary = new(true)
		}
		if w.PollInterval == 0 {
			w.PollInterval = Duration(30 * time.Second)
		}
		if w.FullReconcileInterval == 0 {
			w.FullReconcileInterval = Duration(5 * time.Minute)
		}
		if w.MaxConcurrentRuns == 0 {
			w.MaxConcurrentRuns = 10
		}
		if w.RunTimeoutSeconds == 0 {
			w.RunTimeoutSeconds = 3600
		}
		if w.HookTimeoutSeconds == 0 {
			w.HookTimeoutSeconds = 120
		}
		if w.MaxSessionTokens == 0 {
			w.MaxSessionTokens = 100000000
		}
		if w.MaxPostChars == 0 {
			w.MaxPostChars = 12000
		}
		if w.InitialContextTokens == 0 {
			w.InitialContextTokens = 100000
		}
		if (w.MessageBatchWindow != 0 && w.MessageBatchWindow.Value() < time.Millisecond) || w.PollInterval.Value() < time.Second || w.FullReconcileInterval < w.PollInterval || w.MaxConcurrentRuns < 1 || w.RunTimeoutSeconds < 1 || w.HookTimeoutSeconds < 1 || w.MaxSessionTokens < 1 || w.MaxPostChars < 64 || w.MaxPostChars > 16383 || w.InitialContextTokens < 64 {
			return fmt.Errorf("workflow %s: invalid limits", w.ID)
		}
		if w.Files.MaxPerPost == 0 {
			w.Files.MaxPerPost = 5
		}
		if w.Files.MaxFileBytes == 0 {
			w.Files.MaxFileBytes = 10 << 20
		}
		if w.Files.MaxImageBytes == 0 {
			w.Files.MaxImageBytes = 20 << 20
		}
		if w.Files.MaxBatchBytes == 0 {
			w.Files.MaxBatchBytes = 100 << 20
		}
		if w.Files.MaxOutputFiles == 0 {
			w.Files.MaxOutputFiles = 5
		}
		if w.Files.MaxOutputBytes == 0 {
			w.Files.MaxOutputBytes = 30 << 20
		}
		if w.Files.MaxPerPost < 1 || w.Files.MaxPerPost > 100 || w.Files.MaxOutputFiles < 1 || w.Files.MaxOutputFiles > 100 || w.Files.MaxFileBytes < 1 || w.Files.MaxImageBytes < 1 || w.Files.MaxBatchBytes < 1 || w.Files.MaxBatchBytes > 100<<20 || w.Files.MaxOutputBytes < 1 {
			return errors.New("invalid attachment limits")
		}
		if w.Links.Enabled == nil {
			w.Links.Enabled = new(true)
		}
		if w.Links.MaxLinks == 0 {
			w.Links.MaxLinks = 5
		}
		if w.Links.MaxPosts == 0 {
			w.Links.MaxPosts = 20
		}
		if w.Links.MaxLinks < 1 || w.Links.MaxLinks > 5 || w.Links.MaxPosts < 2 || w.Links.MaxPosts > 20 {
			return errors.New("invalid link expansion limits")
		}
		if len(w.ChatAccess) == 0 && w.LocalBeforeRunPython != "" && (len(w.LocalBeforeRunPython) > 64<<10 || len(sandbox.LocalBeforeRun(w.LocalBeforeRunPython)) > 64<<10 || strings.ContainsRune(w.LocalBeforeRunPython, 0) || w.Access == nil || !w.Access.LocalServices && (!w.ParticipantRouting || !w.Access.ConnectorInput || !w.Access.LocalFiles)) {
			return errors.New("local before-run Python requires local services and at most 64 KiB without NUL")
		}
		if a := w.Access; a != nil {
			if slices.ContainsFunc(w.TriggerBotIDs, a.ReceiveOnly) {
				return errors.New("protected receive-only recipient cannot trigger runs")
			}
			if a.ConnectorInput && (w.AgentID == "" || a.ScopeContext["agent_id"] != w.AgentID || !a.VerifyAccountCards ||
				a.LocalPolicy() || a.LocalProviderContext || a.Peer != nil || len(w.EnvFrom) != 0 || w.TranscribeVoice) {
				return errors.New("connector input requires signed corporate access without transport environment references")
			}
			if len(a.BotRecipients) > 0 && (w.AgentID == "" || a.ScopeContext["agent_id"] != w.AgentID) {
				return errors.New("registered bot recipients require the matching corporate agent")
			}
			if err := a.Validate(); err != nil {
				return err
			}
			if a.OrdinaryAgentUse {
				if len(w.IncludeIDs)+len(w.ExcludeIDs)+len(w.TriggerBotIDs)+len(w.Services)+len(w.EnvFrom)+len(w.Modes)+len(w.MemorySharedServices) != 0 ||
					w.Memory || w.MemorySharedRevision != "" || w.AgentID != "" || len(w.ChatAccess) != 0 || w.LocalBeforeRunPython != "" ||
					w.AdmissionCheckpoint != nil || w.TranscribeVoice || *w.SendCommentary || !*w.StartOnMention || *w.Links.Enabled {
					return errors.New("ordinary conversation requires an isolated text-only workflow without fixed audiences, services or memory")
				}
			}
			if a.ChannelOnly && (!a.OrdinaryAgentUse && a.Peer == nil || len(w.Services) != 0 || len(w.EnvFrom) != 0 || len(w.TriggerBotIDs) != 0) {
				return errors.New("channel-only workflows require a fixed peer and no services, harness secrets or bot triggers")
			}
			if a.LocalServices && (a.ChannelOnly || a.Peer == nil || len(w.Services) == 0 || len(w.EnvFrom) != 0 || len(w.TriggerBotIDs) != 0) {
				return errors.New("local-service workflows require a fixed peer and selected services, without channel-only mode, harness secrets or bot triggers")
			}
			hasDestination := w.PrivateChannels || w.PublicTeamAudience || w.ParticipantRouting && (w.DirectMessages || w.GroupMessages)
			if !a.OrdinaryAgentUse && ((!a.ChannelOnly && len(w.Services) == 0) || !w.ParticipantRouting && len(w.IncludeIDs) == 0 || !hasDestination || w.DirectMessages && w.AgentID == "" || w.GroupMessages && !w.ParticipantRouting || !*w.StartOnMention || *w.Links.Enabled) {
				return errors.New("protected workflows require services, a verified audience, mentions and disabled link expansion")
			}
		}
		if err := w.ValidateCheckpoint(); err != nil {
			return err
		}
		// Runtime polling and drain switches do not invalidate a retained sandbox.
		semantic := *w
		semantic.Mattermost = Endpoint{}
		semantic.EffectiveRevision = ""
		semantic.HistoryNamespaces = nil
		semantic.Since = time.Time{}
		semantic.ReconcileFrom = ""
		semantic.Draining = false
		semantic.ParticipantModels = false
		semantic.PollInterval = 0
		semantic.FullReconcileInterval = 0
		semantic.MaxConcurrentRuns = 0
		semantic.IncludeIDs = nil
		semantic.ExcludeIDs = nil
		semantic.TriggerBotIDs = nil
		semantic.StartOnMention = nil
		semantic.AutoContinueSingleHumanThreads = nil
		semantic.DirectMessages = false
		semantic.PrivateChannels = false
		semantic.GroupMessages = false
		semantic.MessageBatchWindow = 0
		// A message-format change requires a fresh session even when the workflow file is unchanged.
		revision := func(hookDigest string) string {
			if w.Access != nil && w.Access.LocalServices {
				hookDigest += ":" + sandbox.LocalDigest()
			}
			b, _ := json.Marshal(semantic)
			h := sha256.Sum256(append(b, (hookDigest + ":mattermost-front-matter-v2")...))
			return w.Revision + ":" + hex.EncodeToString(h[:])
		}
		w.EffectiveRevision = revision(sandbox.Digest())
		w.previousFileRevision = revision(sandbox.PreviousDigest)
		w.pairedFileRevision = ""
		if w.SkillBundleSHA256 == "" && !w.OrdinaryUse() && !w.Access.LocalPolicy() && (w.Access == nil || !w.Access.ConnectorInput) {
			w.pairedFileRevision = revision(sandbox.PairedDigest)
		}
		w.skillRevisions = nil
		suffix := ""
		if w.SkillBundleSHA256 != "" {
			// Compute from the original normalized workflow, before routing,
			// profile selection or the live service projection changes its fields.
			w.skillRevisions = make(map[string]skillRevision)
			for _, template := range append(slices.Clone(w.CompatibleSandboxTemplates), w.SandboxTemplate) {
				semantic.SandboxTemplate = template
				w.skillRevisions[revision(sandbox.Digest())] = skillRevision{template: template}
				w.skillRevisions[revision(sandbox.PreviousDigest)] = skillRevision{template: template, previous: true}
			}
			semantic.SandboxTemplate = w.SandboxTemplate
			suffix = skillSuffix + w.SkillBundleSHA256
			w.EffectiveRevision += suffix
		}
		// Exact preceding hook only for source recovery, never for a script update.
		w.recoveryRevision = revision("b10f85ea0e40a2aa70ebadc2cb5178a85e42dca7270902b82ba56cb7e302d85d") + suffix
		w.alternatePublicRevision = ""
		if w.ParticipantRouting {
			// Preserve both accepted hashes. The public route flag used to
			// participate in the hash even for an unrelated private thread.
			semantic.PublicTeamAudience = !semantic.PublicTeamAudience
			w.alternatePublicRevision = revision(sandbox.Digest()) + suffix
		}
	}
	for i, w := range c.Workflows {
		for _, other := range c.Workflows[i+1:] {
			if w.Mattermost != other.Mattermost {
				continue
			}
			if w.DirectMessages && other.DirectMessages && (!w.scopedDirectRoute() || !other.scopedDirectRoute()) {
				return errors.New("direct message workflows must have disjoint signed routes or an ordinary fallback")
			}
			if len(w.IncludeIDs) == 0 && len(other.IncludeIDs) == 0 && !separateGroupRoute(w, other) && !separateGroupRoute(other, w) {
				return errors.New("multiple generic workflows")
			}
			for _, id := range w.IncludeIDs {
				if slices.Contains(other.IncludeIDs, id) && !slices.Contains(w.ExcludeIDs, id) && !slices.Contains(other.ExcludeIDs, id) {
					return errors.New("overlapping workflow channels")
				}
			}
		}
	}
	return nil
}

// RetainsRevision preserves the original digest for existing public routes
// and recognizes the same configuration before public routing was enabled.
func (w Workflow) RetainsRevision(revision string) bool {
	return revision == w.EffectiveRevision || w.ParticipantRouting && revision != "" && revision == w.alternatePublicRevision
}

// RecoveryRevision does not authorize reusing a sandbox.
func (w Workflow) RecoveryRevision(revision string) bool {
	return revision != "" && (revision == w.EffectiveRevision || revision == w.recoveryRevision)
}

// PreviousFileRevision is only a candidate for continuing a session. It does
// not authorize replaying an old admission or treating its receipts as new.
func (w Workflow) PreviousFileRevision(revision string) bool {
	return revision != "" && revision == w.previousFileRevision && revision != w.EffectiveRevision
}

// PairedFileRevision applies only to replacing standard file commands.
// It cannot extend transcript, history file or skill eligibility.
func (w Workflow) PairedFileRevision(revision string) bool {
	return revision != "" && revision == w.pairedFileRevision && revision != w.EffectiveRevision
}

// An ordinary conversation yields to an explicit channel owner in Route.
// A legacy DM owner ignores channel filters and must remain the only DM owner.
func (w Workflow) scopedDirectRoute() bool {
	if w.OrdinaryUse() || w.ParticipantRouting {
		return true
	}
	if w.AgentID == "" || len(w.IncludeIDs) == 0 {
		return false
	}
	for _, chat := range w.IncludeIDs {
		if w.ChatAccess[chat].Deny {
			continue
		}
		selected, err := w.ForChat(chat)
		if err != nil || selected.Access == nil || selected.Access.LocalPolicy() || !selected.Access.VerifyAccountCards || selected.Access.ScopeContext["agent_id"] != w.AgentID {
			return false
		}
	}
	return true
}

// A separate ordinary route may own group DMs only while their signed route is disabled.
func separateGroupRoute(group, signed Workflow) bool {
	return group.OrdinaryUse() && group.GroupMessages && !group.PublicTeamAudience && !group.DirectMessages && !group.PrivateChannels &&
		signed.ParticipantRouting && !signed.GroupMessages && signed.Access.BotID == group.Access.BotID && signed.Access.Namespace == group.Access.Namespace
}

// AdmissionFrom applies only to new input. Since remains the boundary for
// historical imports, retired authorization and deferred root verification.
func (w Workflow) AdmissionFrom() time.Time {
	if w.AdmitFrom.After(w.Since) {
		return w.AdmitFrom
	}
	return w.Since
}

func (c Config) Route(channelID, kind string) (*Workflow, error) {
	var selected *Workflow
	specialized := false
	for _, w := range c.Workflows {
		if slices.Contains(w.IncludeIDs, channelID) {
			specialized = true
		}
	}
	for i := range c.Workflows {
		w := &c.Workflows[i]
		if len(w.ChatAccess) > 0 {
			if !slices.Contains(w.IncludeIDs, channelID) {
				continue
			}
			if w.ChatAccess[channelID].Deny {
				continue
			}
			resolved, err := w.ForChat(channelID)
			if err != nil {
				return nil, err
			}
			w = &resolved
		}
		allowed := kind == "O" || kind == "P" && w.PrivateChannels || kind == "G" && w.GroupMessages || kind == "D" && w.DirectMessages
		if !allowed || (w.OrdinaryUse() || w.ParticipantRouting) && kind == "O" && !w.PublicTeamAudience {
			continue
		}
		if (kind != "D" || w.AgentID != "" || w.OrdinaryUse()) && (slices.Contains(w.ExcludeIDs, channelID) || len(w.IncludeIDs) > 0 && !slices.Contains(w.IncludeIDs, channelID) || len(w.IncludeIDs) == 0 && specialized) {
			continue
		}
		if selected != nil {
			return nil, errors.New("ambiguous channel owner")
		}
		resolved, err := w.ForChat(channelID)
		if err != nil {
			return nil, err
		}
		selected = &resolved
	}
	return selected, nil
}
func Secret(name string) (string, error) {
	value := os.Getenv(name)
	if value == "" {
		return "", fmt.Errorf("required environment variable %s is unset", name)
	}
	return value, nil
}

// Groups separates connections while retaining routing between workflows using
// the same Mattermost URL and credential reference.
func (c Config) Groups() map[Endpoint]Config {
	groups := map[Endpoint]Config{}
	for _, workflow := range c.Workflows {
		group, ok := groups[workflow.Mattermost]
		if !ok {
			group = c
			group.Workflows = nil
		}
		group.Workflows = append(group.Workflows, workflow)
		groups[workflow.Mattermost] = group
	}
	return groups
}

// Source identifies the installation and authenticated bot without deployment IDs.
func (e Endpoint) Source(botID string) string {
	hash := sha256.Sum256([]byte(e.BaseURL + "\n" + botID))
	return hex.EncodeToString(hash[:16])
}

type ChatAccess struct {
	StateRef string  `yaml:"state_ref" json:"state_ref,omitzero"`
	Mode     string  `yaml:"mode" json:"mode,omitzero"`
	Access   *Access `yaml:"access_context" json:"access_context"`
	Deny     bool    `yaml:"deny" json:"deny,omitzero"`
}

func (w Workflow) ForChat(chat string) (Workflow, error) {
	if w.ParticipantRouting {
		if !ValidID(chat) || len(w.IncludeIDs) > 0 && !slices.Contains(w.IncludeIDs, chat) {
			return Workflow{}, errors.New("invalid participant channel")
		}
		w.IncludeIDs = []string{chat}
		return w, nil
	}
	if len(w.ChatAccess) == 0 {
		return w, nil
	}
	entry, ok := w.ChatAccess[chat]
	if !ok || entry.Deny || entry.Access == nil {
		return Workflow{}, errors.New("chat is not allowed")
	}
	if entry.Mode != "" {
		mode, ok := w.Modes[entry.Mode]
		if !ok {
			return Workflow{}, errors.New("unknown chat mode")
		}
		for _, service := range mode.Services {
			if !slices.Contains(w.Services, service) {
				return Workflow{}, errors.New("mode exceeds agent service ceiling")
			}
		}
		if mode.Services != nil {
			w.Services = slices.Clone(mode.Services)
		}
		if mode.ServicesCeilingPolicy != nil {
			for _, service := range w.Services {
				if !slices.Contains(mode.ServicesCeilingPolicy.Services, service) {
					return Workflow{}, errors.New("personal service ceiling exceeded")
				}
			}
		}
		if mode.Memory != nil {
			w.Memory = *mode.Memory
		}
		if mode.MemorySharedServices != nil {
			w.MemorySharedServices = slices.Clone(mode.MemorySharedServices)
		}
		if mode.MemorySharedRevision != nil {
			w.MemorySharedRevision = *mode.MemorySharedRevision
		}
		if mode.PrivateChannels != nil {
			w.PrivateChannels = *mode.PrivateChannels
		}
		if mode.PublicTeamAudience != nil {
			w.PublicTeamAudience = *mode.PublicTeamAudience
		}
		if mode.ReconcileFrom != "" {
			w.ReconcileFrom = mode.ReconcileFrom
			parsed, err := time.Parse(time.RFC3339, w.ReconcileFrom)
			if err != nil {
				return Workflow{}, err
			}
			w.Since = parsed
		}
		w.AdmissionCheckpoint = mode.AdmissionCheckpoint
		if mode.StartOnMention != nil {
			w.StartOnMention = mode.StartOnMention
		}
	}
	if entry.StateRef != "" {
		w.ID = entry.StateRef
	}
	w.Modes = nil
	w.ChatAccess = nil
	w.IncludeIDs = []string{chat}
	w.Access = entry.Access
	return w, nil
}

type ServiceCeilingPolicy struct {
	Services []string `yaml:"services" json:"services"`
	Revision string   `yaml:"revision" json:"revision"`
}
type ChatMode struct {
	PrivateChannels       *bool                 `yaml:"private_channels" json:"private_channels,omitzero"`
	PublicTeamAudience    *bool                 `yaml:"public_team_audience" json:"public_team_audience,omitzero"`
	ReconcileFrom         string                `yaml:"reconcile_from" json:"reconcile_from,omitzero"`
	AdmissionCheckpoint   *AdmissionCheckpoint  `yaml:"admission_checkpoint" json:"admission_checkpoint,omitzero"`
	Services              []string              `yaml:"services" json:"services,omitzero"`
	Memory                *bool                 `yaml:"memory" json:"memory,omitzero"`
	MemorySharedServices  []string              `yaml:"memory_shared_services" json:"memory_shared_services,omitzero"`
	MemorySharedRevision  *string               `yaml:"memory_shared_revision" json:"memory_shared_revision,omitzero"`
	ServicesCeilingPolicy *ServiceCeilingPolicy `yaml:"services_ceiling_policy" json:"services_ceiling_policy,omitzero"`
	StartOnMention        *bool                 `yaml:"start_on_mention" json:"start_on_mention,omitzero"`
}
