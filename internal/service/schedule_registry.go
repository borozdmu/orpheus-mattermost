// A separately operated registrar publishes one short-lived approved occurrence
// per schedule to a root-owned read-only directory. The connector never accepts
// an owner, channel, prompt, or schedule definition from the calling service.
// The protocol is the same as in orpheus-telegram.
package service

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

var errScheduleUnconfirmed = errors.New("schedule unconfirmed")

// scheduleRegistryDir is a variable only for tests.
var scheduleRegistryDir = "/run/approved-schedule-occurrences"

type occurrenceRegistry struct {
	path  string
	token string
}

func registryFile(dir, name string) ([]byte, error) {
	return boundedRegistryFile(dir, name, 8192)
}

func boundedRegistryFile(dir, name string, maximum int64) ([]byte, error) {
	d, err := os.Lstat(dir)
	if err != nil || !d.IsDir() || d.Sys().(*syscall.Stat_t).Uid != 0 || d.Mode().Perm()&0022 != 0 {
		return nil, errScheduleUnconfirmed
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errScheduleUnconfirmed
	}
	defer func() { _ = root.Close() }()
	pinned, err := root.Stat(".")
	if err != nil || !os.SameFile(d, pinned) {
		return nil, errScheduleUnconfirmed
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errScheduleUnconfirmed
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Uid != 0 || st.Mode().Perm()&0027 != 0 || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, errScheduleUnconfirmed
	}
	b, err := io.ReadAll(io.LimitReader(f, maximum+1))
	if err != nil || int64(len(b)) > maximum || int64(len(b)) != st.Size() {
		return nil, errScheduleUnconfirmed
	}
	current, err := root.Lstat(name)
	if err != nil || !os.SameFile(st, current) || st.Mode() != current.Mode() || current.Size() != st.Size() ||
		current.Sys().(*syscall.Stat_t).Nlink != 1 || !current.ModTime().Equal(st.ModTime()) {
		return nil, errScheduleUnconfirmed
	}
	again, err := os.Lstat(dir)
	if err != nil || !os.SameFile(d, again) || again.Mode().Perm()&0022 != 0 {
		return nil, errScheduleUnconfirmed
	}
	return b, nil
}

func (v occurrenceRegistry) approved(r *http.Request) (registeredOccurrence, error) {
	return v.lookup(r, false)
}

func (v occurrenceRegistry) callerCurrent() bool {
	token, err := registryFile(v.path, "caller.key")
	return err == nil && subtle.ConstantTimeCompare([]byte(strings.TrimSuffix(string(token), "\n")), []byte(v.token)) == 1
}

func (p registeredOccurrence) stillPublished(path string) bool {
	current, err := readOccurrence(path, p.Schedule, p.Occurrence)
	return err == nil && reflect.DeepEqual(current, p) && p.current(time.Now())
}

func (v occurrenceRegistry) lookup(r *http.Request, final bool) (registeredOccurrence, error) {
	var empty registeredOccurrence
	if r.Method != http.MethodPost || len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+v.token)) != 1 || r.URL.RawQuery != "" || r.URL.RawPath != "" || r.URL.ForceQuery || len(r.TransferEncoding) != 0 || len(r.Header.Values("Content-Encoding")) != 0 || (!final && r.ContentLength != 0) || (final && (r.ContentLength <= 0 || r.ContentLength > agentcontract.MaxScheduledEnvelopeBytes)) {
		return empty, errScheduleUnconfirmed
	}
	s, err := uuid.Parse(r.PathValue("schedule"))
	if err != nil || s == uuid.Nil || s.String() != r.PathValue("schedule") {
		return empty, errScheduleUnconfirmed
	}
	o, err := uuid.Parse(r.PathValue("occurrence"))
	if err != nil || o == uuid.Nil || o.String() != r.PathValue("occurrence") {
		return empty, errScheduleUnconfirmed
	}
	if !v.callerCurrent() {
		return empty, errScheduleUnconfirmed
	}
	return readOccurrence(v.path, s, o)
}

func readOccurrence(path string, s, o uuid.UUID) (registeredOccurrence, error) {
	const maxRecord = 6*agentcontract.MaxScheduledBriefBytes + 128*1024 // Space JSON envelope including escapes.
	raw, err := boundedRegistryFile(path, s.String()+".json", maxRecord)
	if err != nil {
		return registeredOccurrence{}, errScheduleUnconfirmed
	}
	return decodeOccurrence(raw, s, o)
}

func decodeOccurrence(raw []byte, s, o uuid.UUID) (registeredOccurrence, error) {
	var p registeredOccurrence
	if jsonv2.Unmarshal(raw, &p, jsonv2.RejectUnknownMembers(true)) != nil || p.Schedule != s || p.Occurrence != o || s == o || s == uuid.Nil || o == uuid.Nil {
		return registeredOccurrence{}, errScheduleUnconfirmed
	}
	if p.participants() {
		fields, ok := exactFields(raw, "Schedule", "Occurrence", "Source", "Agent", "Actor", "Principal", "Slot", "Text", "Chat",
			"WorkspaceID", "RenderedPrefix", "AuthorizedAt", "ValidUntil", "root_id", "audience_mode", "DispatchKey", "CoreLaunch")
		if !ok || !occurrenceSource.MatchString(p.Source) || !config.ValidID(p.Chat) || !config.ValidID(p.Actor) ||
			!config.ValidID(p.RootID) || p.WorkspaceID == uuid.Nil || p.DispatchKey == uuid.Nil || !p.validLaunch() ||
			p.Slot.IsZero() || p.AuthorizedAt.Before(p.Slot) || !p.ValidUntil.After(p.AuthorizedAt) || p.ValidUntil.After(p.AuthorizedAt.Add(5*time.Minute)) {
			return registeredOccurrence{}, errScheduleUnconfirmed
		}
		launch, ok := exactFields(fields["CoreLaunch"], "operator", "profile", "model", "template", "context_sha256", "metadata_sha256")
		if !ok {
			return registeredOccurrence{}, errScheduleUnconfirmed
		}
		// Only the six operator fields come from Box. The receiver binds
		// the invocation, workspace and signed assignment itself.
		if _, ok := exactFields(launch["operator"], "key_id", "instance_id", "generation_id", "deployment_id", "operator_binding_id", "policy_agent"); !ok {
			return registeredOccurrence{}, errScheduleUnconfirmed
		}
	} else if len(raw) > 8192 || p.AudienceMode != "" || p.CoreLaunch != nil || p.RootID != "" || p.WorkspaceID != uuid.Nil ||
		p.DispatchKey != uuid.Nil || !p.AuthorizedAt.IsZero() || !p.ValidUntil.IsZero() || p.RenderedPrefix != "" {
		return registeredOccurrence{}, errScheduleUnconfirmed
	}
	return p, nil
}

func (p registeredOccurrence) matches(a agentcontract.Assignment, now time.Time) bool {
	if !p.current(now) || a.Delivery.Source != p.Source || a.Delivery.Connector != "mattermost" || a.Delivery.Chat != p.Chat ||
		a.Delivery.Thread != "space-schedule:"+p.Schedule.String() || a.Delivery.Message != "space-occurrence:"+p.Occurrence.String() ||
		a.InvocationID != p.Occurrence || a.Agent != p.Agent || a.Author.ID != p.Actor || a.Author.PrincipalID != p.Principal || a.Author.BotID != "" {
		return false
	}
	if p.participants() {
		return a.ScheduledText != nil && *a.ScheduledText == p.marker() && a.ContinuousRun && a.Text == p.RenderedPrefix+p.Text &&
			!a.Confirmation.ObservedAt.Before(p.AuthorizedAt) && strings.HasSuffix(a.Confirmation.Revision, p.launchSuffix())
	}
	// Box registers the workflow revision. The signed observation also
	// binds an optional service bot. confirmCorporate checks the exact
	// revision, including that bot, against the live channel and route.
	revision, peer, present := strings.Cut(a.Confirmation.Revision, ":service:")
	return a.ScheduledText == nil && p.Revision == revision && (!present || config.ValidID(peer)) && p.Text == a.Text
}

// scheduleHandler is nil when the operator did not mount the registry.
func scheduleHandler(lookup func(string) *Engine) (http.Handler, error) {
	if _, err := os.Lstat(scheduleRegistryDir); os.IsNotExist(err) {
		return nil, nil
	}
	b, err := registryFile(scheduleRegistryDir, "caller.key")
	if err != nil {
		return nil, err
	}
	token := strings.TrimSuffix(string(b), "\n")
	if len(token) < 32 || len(token) > 128 || strings.ContainsAny(token, " \r\n\t") {
		return nil, errScheduleUnconfirmed
	}
	registry := occurrenceRegistry{scheduleRegistryDir, token}
	witness := privateScheduleHandler(registry, lookup)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/assignment-request") {
			witness.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		response, err := registry.proof(r, lookup)
		if err != nil {
			http.Error(w, "schedule unconfirmed", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}), nil
}

// A scheduled confirmation also expires when its registration is removed or
// replaced. An ordinary Mattermost assignment needs no schedule registration.
func currentSchedule(a agentcontract.Assignment, source string, now time.Time) bool {
	const prefix = "space-occurrence:"
	if !strings.HasPrefix(a.Delivery.Message, prefix) {
		return !strings.HasPrefix(a.Delivery.Thread, "space-schedule:")
	}
	s, err := uuid.Parse(strings.TrimPrefix(a.Delivery.Thread, "space-schedule:"))
	if err != nil || a.Delivery.Thread != "space-schedule:"+s.String() {
		return false
	}
	o, err := uuid.Parse(strings.TrimPrefix(a.Delivery.Message, prefix))
	if err != nil || a.Delivery.Message != prefix+o.String() || a.InvocationID != o {
		return false
	}
	p, err := readOccurrence(scheduleRegistryDir, s, o)
	return err == nil && p.Source == source && p.matches(a, now)
}

// Core confirms a scheduled assignment without a probe header. Derive the
// correlation ID from the approved occurrence, so the host observer can match
// the content-free route events with the same Space job. An explicit probe
// header keeps priority. Ordinary assignments get no trace.
func occurrenceTrace(o uuid.UUID) string {
	id := uuid.NewSHA1(o, []byte("audience/confirm"))
	return hex.EncodeToString(id[:])
}

func scheduleTrace(ctx context.Context, thread, message string) context.Context {
	if trace, _ := ctx.Value(directoryProbeKey{}).(string); trace != "" {
		return ctx
	}
	const prefix = "space-occurrence:"
	if !strings.HasPrefix(thread, "space-schedule:") || !strings.HasPrefix(message, prefix) {
		return ctx
	}
	o, err := uuid.Parse(strings.TrimPrefix(message, prefix))
	if err != nil || o == uuid.Nil || message != prefix+o.String() {
		return ctx
	}
	return context.WithValue(ctx, directoryProbeKey{}, occurrenceTrace(o))
}

// The Core verification key lives outside the Space publication directory.
// A schedule registrar cannot choose a key, source or workspace through HTTP.
var occurrenceSource = regexp.MustCompile("^[0-9a-f]{32}$")
var occurrenceID = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$")

func enrollOccurrence(ctx context.Context, hint agentcontract.OccurrenceWitnessProof) (agentcontract.OccurrenceWitnessConfig, error) {
	var denied agentcontract.OccurrenceWitnessConfig
	sid, e1 := uuid.Parse(hint.ScheduleID)
	oid, e2 := uuid.Parse(hint.OccurrenceID)
	if e1 != nil || e2 != nil || !occurrenceID.MatchString(hint.KeyID) {
		return denied, errScheduleUnconfirmed
	}
	p, err := readOccurrence(scheduleRegistryDir, sid, oid)
	if err != nil || !p.participants() || !p.current(time.Now()) || !occurrenceSource.MatchString(p.Source) {
		return denied, errScheduleUnconfirmed
	}
	key, err := registryFile(addressDirectory, p.Source+"."+p.WorkspaceID.String()+"."+hint.KeyID+".witness.key")
	if err != nil || len(key) != 32 || string(key) == os.Getenv("ORPHEUS_AUDIENCE_SECRET") || ctx.Err() != nil {
		return denied, errScheduleUnconfirmed
	}
	return agentcontract.OccurrenceWitnessConfig{Source: p.Source, WorkspaceID: p.WorkspaceID.String(), KeyID: hint.KeyID, Key: [32]byte(key)}, nil
}
