package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

// The trusted schedule owner and occurrence are verified by the caller against
// the Space control plane. No Mattermost post, reaction or delivery is created.
type coreLaunch struct {
	Operator    api.ScheduleAgentBinding `json:"operator"`
	Profile     string                   `json:"profile"`
	Model       *string                  `json:"model"`
	Template    string                   `json:"template"`
	ContextSHA  string                   `json:"context_sha256"`
	MetadataSHA string                   `json:"metadata_sha256"`
}

type registeredOccurrence struct {
	CoreLaunch                                                           *coreLaunch
	Schedule, Occurrence                                                 uuid.UUID
	Slot                                                                 time.Time
	Source, Agent, Actor, Principal, ReadersDigest, Revision, Text, Chat string
	AudienceMode                                                         string `json:"audience_mode,omitzero"`
	RootID                                                               string `json:"root_id,omitzero"`
	WorkspaceID, DispatchKey                                             uuid.UUID
	AuthorizedAt, ValidUntil                                             time.Time
	RenderedPrefix                                                       string
}

// A participant registration is renewed by Space for this occurrence.
func (p registeredOccurrence) participants() bool { return p.AudienceMode == "participants" }
func (p registeredOccurrence) current(now time.Time) bool {
	if !p.participants() {
		// The service record still carries its historical digest. Only the
		// live observation below determines this occurrence's readers.
		_, validDigest := addressKey(p.ReadersDigest)
		return validDigest && p.AudienceMode == "" && p.RootID == "" && p.WorkspaceID == uuid.Nil &&
			!now.Before(p.Slot) && now.Before(p.Slot.Add(5*time.Minute))
	}
	return p.WorkspaceID != uuid.Nil && p.DispatchKey != uuid.Nil && p.ReadersDigest == "" && p.Revision == "" &&
		config.ValidID(p.RootID) && !p.AuthorizedAt.Before(p.Slot) && !now.Before(p.AuthorizedAt) && now.Before(p.ValidUntil)
}
func (p registeredOccurrence) marker() agentcontract.ScheduledText {
	digest := sha256.Sum256([]byte(p.Text))
	return agentcontract.ScheduledText{Schema: agentcontract.ScheduledFullTextSchema, WorkspaceID: p.WorkspaceID.String(), ScheduleID: p.Schedule.String(),
		OccurrenceID: p.Occurrence.String(), PrefixBytes: len(p.RenderedPrefix), BriefSHA256: hex.EncodeToString(digest[:])}
}

// Post lookup must identify the original root, not a reply, removed thread or
// root of another channel. Its contents are neither copied nor logged.
func (e *Engine) scheduleRoot(ctx context.Context, channel, root string) bool {
	source, ok := e.MM.(interface {
		Post(context.Context, string) (mattermost.Post, error)
	})
	if !ok || !config.ValidID(root) {
		return false
	}
	post, err := source.Post(ctx, root)
	return err == nil && post.ID == root && post.ChannelID == channel && post.RootID == "" && post.DeleteAt == 0 && post.CreateAt > 0 && !strings.HasPrefix(post.Type, "system_")
}

func (e *Engine) corporateRoute(channel, kind string) (*config.Workflow, error) {
	e.corporateMu.RLock()
	defer e.corporateMu.RUnlock()
	cfg := e.Config
	if e.corporateConfig != nil {
		cfg = *e.corporateConfig
	}
	w, err := cfg.Route(channel, kind)
	if err != nil || w == nil {
		return nil, errors.New("no corporate route")
	}
	copy := *w
	return &copy, nil
}

func (e *Engine) scheduleWitness(ctx context.Context, p registeredOccurrence, now time.Time) (*api.AccessContext, error) {
	begin := time.Now()
	denied := errors.New("schedule audience unconfirmed")
	if p.Schedule == uuid.Nil || p.Occurrence == uuid.Nil || p.Occurrence == p.Schedule || p.Slot.IsZero() || !p.current(now) || (!p.participants() && (p.Slot.Nanosecond() != 0 || p.Slot.Unix()%int64((5*time.Minute)/time.Second) != 0)) || p.Source != e.SourceID || !config.ValidID(p.Chat) || !config.ValidID(p.Actor) || p.Agent == "" || p.Text == "" {
		return nil, denied
	}
	a, task, err := e.observeSchedule(ctx, p)
	if err != nil {
		return nil, denied
	}
	observed := a.ContextObservedAt
	if p.participants() {
		// The joint snapshot starts with Box checking this occurrence.
		// Pin that lower bound, never the slot or a later delivery time.
		// The separate freshness check below still uses the live MM read.
		if observed.Before(p.AuthorizedAt) {
			return nil, denied
		}
		a.ContextObservedAt = p.AuthorizedAt.UTC()
		task.Confirmation.ObservedAt = a.ContextObservedAt
	}
	if task.Seal(os.Getenv("ORPHEUS_AUDIENCE_SECRET")) != nil {
		return nil, denied
	}
	raw, err := json.Marshal(task)
	if err != nil {
		return nil, denied
	}
	a.Assignment = new(json.RawMessage(raw))
	task, err = agentcontract.Decode(raw)
	if err != nil || task.Author.PrincipalID != p.Principal || task.Author.ID != p.Actor || task.Author.BotID != "" || task.InvocationID != p.Occurrence {
		return nil, denied
	}
	if err = e.confirmForThread(ctx, task, &p); err != nil {
		return nil, denied
	}
	if time.Since(observed) >= time.Minute || !p.current(now.Add(time.Since(begin))) {
		return nil, denied
	}
	return a, nil
}

// Observe the live channel, root, employee cards and complete audience without
// issuing an assignment. Admission and completed delivery share this projection.
func (e *Engine) observeSchedule(ctx context.Context, p registeredOccurrence) (*api.AccessContext, agentcontract.Assignment, error) {
	denied := errScheduleUnconfirmed
	thread, message := "space-schedule:"+p.Schedule.String(), "space-occurrence:"+p.Occurrence.String()
	ctx = scheduleTrace(ctx, thread, message)
	ch, err := e.MM.Channel(ctx, p.Chat)
	if err != nil || !ch.ActiveLocal(p.Chat) {
		return nil, agentcontract.Assignment{}, denied
	}
	w, err := e.corporateRoute(p.Chat, ch.Type)
	if err != nil || w.Draining || w.AgentID != p.Agent || w.Access == nil || !w.Access.VerifyAccountCards || (!p.participants() && w.EffectiveRevision != p.Revision) || !slices.Contains(w.Services, "kord") {
		return nil, agentcontract.Assignment{}, denied
	}
	if p.participants() && (!w.ParticipantRouting || w.Mattermost.Source(e.Bot.ID) != e.SourceID || !e.scheduleRoot(ctx, p.Chat, p.RootID)) {
		return nil, agentcontract.Assignment{}, denied
	}
	key := conversation.Key{Source: e.SourceID, Workflow: w.ID, Channel: p.Chat, Root: thread}
	roster, observed, err := e.confirmAudience(ctx, *w, key)
	// The initial membership check already consults the live directory.
	// Preserve a confirmed refusal at either read, never a partial roster.
	if errors.Is(err, errObservedDenial) {
		return nil, agentcontract.Assignment{}, errObservedDenial
	}
	if err != nil {
		return nil, agentcontract.Assignment{}, denied
	}
	// Use one directory projection for both the service scope and the
	// signed readers. Only the per-request workflow copy receives it.
	resolved, err := resolveLiveHumans(ctx, *w.Access, roster)
	if errors.Is(err, errObservedDenial) {
		return nil, agentcontract.Assignment{}, errObservedDenial
	}
	if err != nil {
		return nil, agentcontract.Assignment{}, denied
	}
	w.Access = &resolved
	scope, allowed, err := projectAccess(resolved, roster, p.Actor)
	if err != nil {
		return nil, agentcontract.Assignment{}, denied
	}
	if p.participants() {
		// This is a new run, never an input channel to an existing one.
		allowed = []api.AccessSubject{}
	} else if readerHash(scope[resolved.IdentityProjection.AudienceField]) == "" {
		return nil, agentcontract.Assignment{}, denied
	}
	descriptor, err := e.describeAudience(ctx, *w, key, roster)
	if err != nil {
		return nil, agentcontract.Assignment{}, denied
	}
	a := &api.AccessContext{InvocationID: p.Occurrence, Subject: api.AccessSubject{Namespace: w.Access.Namespace, ID: p.Actor}, ScopeContext: scope, ContextObservedAt: observed, AllowedInputSubjects: &allowed}
	route := agentcontract.Route{Connector: "mattermost", Source: e.SourceID, Chat: p.Chat, Thread: thread, Message: message}
	readers, err := corporateReaders(*w, roster)
	if err != nil {
		return nil, agentcontract.Assignment{}, err
	}
	var author agentcontract.Principal
	for _, r := range readers {
		if r.ID == a.Subject.ID {
			author = r
		}
	}
	task := agentcontract.Assignment{Audience: descriptor, ProviderContext: a.ScopeContext, Schema: agentcontract.Version, InvocationID: a.InvocationID, Agent: w.AgentID, Author: author, Readers: readers, Text: p.Text, Delivery: route, Confirmation: agentcontract.Confirmation{Revision: audienceRevision(*w, roster), ObservedAt: a.ContextObservedAt}}
	if p.participants() {
		mark := p.marker()
		task.Text = p.RenderedPrefix + p.Text
		task.ScheduledText = &mark
		task.Confirmation.Revision += p.launchSuffix()
		task.ContinuousRun = true
	}
	return a, task, nil
}

// The only inputs from the requester are two opaque references. The author,
// channel, current slot and readers must come from an independent registrar.
func privateScheduleHandler(registry occurrenceRegistry, lookup func(string) *Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		p, err := registry.approved(r)
		if err != nil {
			http.Error(w, "schedule unconfirmed", http.StatusForbidden)
			return
		}
		e := lookup(p.Source)
		if e == nil {
			http.Error(w, "schedule unconfirmed", http.StatusForbidden)
			return
		}
		a, err := e.scheduleWitness(r.Context(), p, time.Now())
		if err != nil || r.Context().Err() != nil || !p.stillPublished(registry.path) || !registry.callerCurrent() {
			http.Error(w, "schedule unconfirmed", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a)
	})
}
