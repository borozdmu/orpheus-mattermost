package service

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
)

const (
	deliveryRequestDomain  = "orpheus.schedule-delivery.audience.request.v1\x00"
	deliveryResponseDomain = "orpheus.schedule-delivery.audience.response.v1\x00"
	deliverySlotFormat     = "2006-01-02T15:04:05.000000Z"
)

// Replaced only in tests with a private root-owned directory.
var deliveryObservationDir = "/run/approved-schedule-deliveries"

// Same protected acceptance record as Telegram. Box publishes it only for
// the accepted Space/Core pair, independently of the Provider decision.
type acceptedScheduleDelivery struct {
	ScheduleID, OccurrenceID, DispatchKey, DispatchSHA256, WorkspaceID, Source string
	RegistrationSHA256, TargetSHA256, IntentSHA256, ScheduledAt                string
	AssignmentDigest, SessionID, RunID, FileJobID                              string
	AuthorizedAt, ValidUntil                                                   time.Time
}

type deliveryEvidenceRequest struct {
	Schema        string `json:"schema"`
	RequestID     string `json:"request_id"`
	Challenge     string `json:"challenge"`
	Stage         string `json:"stage"`
	WorkspaceID   string `json:"workspace_id"`
	ScheduleID    string `json:"schedule_id"`
	OccurrenceID  string `json:"occurrence_id"`
	PayloadSHA256 string `json:"payload_sha256"`
}

func deliveryUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func (q deliveryEvidenceRequest) valid() bool {
	_, challenge := addressKey(q.Challenge)
	_, payload := addressKey(q.PayloadSHA256)
	return q.Schema == "schedule_delivery_evidence_request.v1" && q.Stage == "send" && challenge && payload &&
		scheduleBindingID(q.RequestID) && deliveryUUID(q.WorkspaceID) && deliveryUUID(q.ScheduleID) &&
		deliveryUUID(q.OccurrenceID) && q.ScheduleID != q.OccurrenceID
}

func (q deliveryEvidenceRequest) acceptance() (acceptedScheduleDelivery, bool) {
	var v acceptedScheduleDelivery
	raw, err := registryFile(deliveryObservationDir, q.OccurrenceID+".json")
	if err != nil || jsonv2.Unmarshal(raw, &v, jsonv2.RejectUnknownMembers(true)) != nil {
		return v, false
	}
	fields, ok := exactFields(raw, "ScheduleID", "OccurrenceID", "DispatchKey", "DispatchSHA256", "WorkspaceID", "Source",
		"RegistrationSHA256", "TargetSHA256", "IntentSHA256", "ScheduledAt", "AssignmentDigest", "SessionID", "RunID",
		"FileJobID", "AuthorizedAt", "ValidUntil")
	now := time.Now()
	if !ok || string(fields["FileJobID"]) != `""` || v.ScheduleID != q.ScheduleID || v.OccurrenceID != q.OccurrenceID ||
		v.WorkspaceID != q.WorkspaceID || !occurrenceSource.MatchString(v.Source) || !deliveryUUID(v.DispatchKey) ||
		!deliveryUUID(v.SessionID) || !deliveryUUID(v.RunID) || v.SessionID == v.RunID || v.DispatchSHA256 != v.IntentSHA256 ||
		v.AuthorizedAt.Location() != time.UTC || v.ValidUntil.Location() != time.UTC || now.Before(v.AuthorizedAt) ||
		!now.Before(v.ValidUntil) || v.ValidUntil.Sub(v.AuthorizedAt) > time.Minute {
		return v, false
	}
	for _, digest := range []string{v.RegistrationSHA256, v.TargetSHA256, v.IntentSHA256, v.AssignmentDigest} {
		if _, ok := addressKey(digest); !ok {
			return v, false
		}
	}
	return v, true
}

func deliveryKeys(p registeredOccurrence) (addressKeys, bool) {
	other, ok := readAddressKeys(p.Source, true)
	if !ok {
		return addressKeys{}, false
	}
	prefix := p.Source + "." + p.WorkspaceID.String() + "."
	witness, err := registryFile(addressDirectory, prefix+p.CoreLaunch.Operator.KeyID+".witness.key")
	if err != nil || len(witness) != 32 {
		return addressKeys{}, false
	}
	var keys addressKeys
	secret := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
	for suffix, target := range map[string]*[32]byte{"request": &keys.request, "response": &keys.response} {
		raw, err := registryFile(addressDirectory, prefix+"delivery."+suffix+".key")
		text := strings.TrimSuffix(string(raw), "\n")
		key, valid := addressKey(text)
		if err != nil || !valid || key == other.request || key == other.response || key == other.proof ||
			hmac.Equal(key[:], witness) || text == secret || hmac.Equal(key[:], []byte(secret)) {
			return addressKeys{}, false
		}
		*target = key
	}
	return keys, keys.request != keys.response
}

type deliveryReader struct {
	ID          string `json:"id"`
	PrincipalID string `json:"principal_id"`
	BotID       string `json:"bot_id,omitempty"`
}

func deliveryNumber(value string) bool {
	n, err := strconv.ParseInt(value, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == value
}

func (e *Engine) deliveryClaims(ctx context.Context, p registeredOccurrence, v acceptedScheduleDelivery, payload string) (map[string]any, bool) {
	core, ok := e.API.(interface {
		CompletedScheduleText(context.Context, uuid.UUID, uuid.UUID) (string, error)
	})
	if !ok || p.Source != e.SourceID || !config.ValidID(e.Bot.ID) ||
		p.DispatchKey.String() != v.DispatchKey || p.WorkspaceID.String() != v.WorkspaceID ||
		p.Slot.Nanosecond()%1000 != 0 || p.Slot.UTC().Format(deliverySlotFormat) != v.ScheduledAt ||
		p.AuthorizedAt.After(v.AuthorizedAt) {
		return nil, false
	}
	text, err := core.CompletedScheduleText(ctx, uuid.MustParse(v.SessionID), uuid.MustParse(v.RunID))
	if err != nil || text == "" {
		return nil, false
	}
	// The Mattermost sender has no file job. Bind the exact text and empty manifest.
	raw, err := json.Marshal([]string{scheduleFingerprint([]byte(text)), scheduleFingerprint([]byte("[]"))})
	if err != nil || scheduleFingerprint(raw) != payload {
		return nil, false
	}
	_, task, err := e.observeSchedule(ctx, p)
	if errors.Is(err, errObservedDenial) && p.participants() {
		// Sign only a negative observation for this completed occurrence.
		// No audience or authority to send is asserted.
		return map[string]any{
			"workspace_id": v.WorkspaceID, "schedule_id": v.ScheduleID, "occurrence_id": v.OccurrenceID, "scheduled_at": v.ScheduledAt,
			"registration_sha256": v.RegistrationSHA256, "target_sha256": v.TargetSHA256, "intent_sha256": v.IntentSHA256,
			"session_id": v.SessionID, "run_id": v.RunID, "payload_sha256": payload,
			"source": e.SourceID, "bot": e.Bot.ID, "chat": p.Chat, "topic": p.RootID,
			"owner": deliveryReader{ID: p.Actor, PrincipalID: p.Principal}, "denial": "agent_access_denied",
		}, false
	}
	if err != nil || !task.Audience.Complete || task.Audience.ChannelID != p.Chat {
		return nil, false
	}
	// As in sameSubmission, compare the live projection at the original
	// snapshot time. Box pins the accepted digest. Do not issue or renew a
	// receipt, or treat the historical launch approval as a new grant.
	task.Confirmation.ObservedAt = p.AuthorizedAt.UTC()
	if !p.matches(task, p.AuthorizedAt) || task.Validate() != nil || !slices.Contains(task.Readers, task.Author) ||
		task.Digest() != v.AssignmentDigest {
		return nil, false
	}
	readers := make([]deliveryReader, 0, len(task.Readers))
	// A human and one registered bot may share an owner. The signed
	// assignment already requires distinct Mattermost accounts.
	humans, owners, bots := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, person := range task.Readers {
		if !config.ValidID(person.ID) || person.ID == e.Bot.ID || person.Namespace != task.Author.Namespace ||
			!deliveryNumber(person.PrincipalID) {
			return nil, false
		}
		seen := humans
		if person.BotID != "" {
			if !deliveryNumber(person.BotID) || bots[person.BotID] {
				return nil, false
			}
			bots[person.BotID] = true
			seen = owners
		}
		if seen[person.PrincipalID] {
			return nil, false
		}
		seen[person.PrincipalID] = true
		readers = append(readers, deliveryReader{person.ID, person.PrincipalID, person.BotID})
	}
	slices.SortFunc(readers, func(a, b deliveryReader) int { return strings.Compare(a.ID, b.ID) })
	owner := deliveryReader{ID: p.Actor, PrincipalID: p.Principal}
	mode := "group"
	switch task.Audience.ChannelType {
	case "D":
		if len(readers) != 1 || readers[0] != owner {
			return nil, false
		}
		mode = "direct"
	case "G", "P", "O":
	default:
		return nil, false
	}
	return map[string]any{
		"workspace_id": v.WorkspaceID, "schedule_id": v.ScheduleID, "occurrence_id": v.OccurrenceID, "scheduled_at": v.ScheduledAt,
		"registration_sha256": v.RegistrationSHA256, "target_sha256": v.TargetSHA256, "intent_sha256": v.IntentSHA256,
		"session_id": v.SessionID, "run_id": v.RunID, "payload_sha256": payload,
		"route": map[string]string{"source": e.SourceID, "bot": e.Bot.ID, "chat": p.Chat, "topic": p.RootID, "policy_chat": p.Chat, "mode": mode},
		"owner": owner, "readers": readers, "recipients": readers, "complete": true,
	}, true
}

func (h *addressWitness) deliveryAudience(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "close")
	deny := func() { http.Error(w, "schedule unconfirmed", http.StatusForbidden) }
	if !localScheduleAudience(r) || r.Method != http.MethodPost || r.RequestURI != deliveryAudiencePath || r.Host != "localhost" ||
		r.ContentLength <= 0 || r.ContentLength > 4096 || len(r.TransferEncoding) != 0 || len(r.Header.Values("Content-Encoding")) != 0 ||
		len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/json" || len(r.Header.Values("Authorization")) != 0 ||
		len(r.Header.Values(deliveryAudienceHeader)) != 1 || len(r.Header.Values(addressHeader)) != 0 || len(r.Header.Values(routeProofHeader)) != 0 {
		deny()
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4097))
	var q deliveryEvidenceRequest
	if err != nil || int64(len(raw)) != r.ContentLength || jsonv2.Unmarshal(raw, &q, jsonv2.RejectUnknownMembers(true)) != nil || !q.valid() {
		deny()
		return
	}
	v, ok := q.acceptance()
	if !ok {
		deny()
		return
	}
	p, err := readOccurrence(scheduleRegistryDir, uuid.MustParse(q.ScheduleID), uuid.MustParse(q.OccurrenceID))
	if err != nil || !p.participants() || p.Source != v.Source || p.WorkspaceID.String() != q.WorkspaceID {
		deny()
		return
	}
	keys, ok := deliveryKeys(p)
	now := time.Now()
	if !ok || !hmac.Equal([]byte(r.Header.Get(deliveryAudienceHeader)), []byte(addressMAC(keys.request, deliveryRequestDomain, raw))) ||
		!now.Before(v.ValidUntil) || !h.reserveUntil(q.RequestID, q.Challenge, v.ValidUntil, now) {
		deny()
		return
	}
	rt := h.lookup(p.Source)
	if rt == nil || rt.Engine == nil {
		deny()
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), v.ValidUntil)
	defer cancel()
	ctx, timeout := context.WithTimeout(ctx, 3500*time.Millisecond)
	defer timeout()
	claims, ok := rt.Engine.deliveryClaims(ctx, p, v, q.PayloadSHA256)
	if !ok && claims["denial"] != "agent_access_denied" {
		deny()
		return
	}
	active, valid := q.acceptance()
	current, err := readOccurrence(scheduleRegistryDir, p.Schedule, p.Occurrence)
	latest, keyOK := deliveryKeys(p)
	at := time.Now()
	until := min(at.Unix()+10, v.ValidUntil.Unix())
	if !valid || active != v || err != nil || !reflect.DeepEqual(current, p) || !keyOK || latest != keys ||
		h.lookup(p.Source) != rt || ctx.Err() != nil || until <= at.Unix() {
		deny()
		return
	}
	body, err := json.Marshal(map[string]any{
		"schema": "schedule_delivery_evidence_response.v1", "request_id": q.RequestID, "challenge": q.Challenge,
		"request_sha256": scheduleFingerprint(raw), "observed_at": at.Unix(), "expires_at": until, "claims": claims,
	})
	if err != nil || len(body) > addressBodyLimit {
		deny()
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set(deliveryAudienceHeader, addressMAC(keys.response, deliveryResponseDomain, body))
	_, _ = w.Write(body)
}
