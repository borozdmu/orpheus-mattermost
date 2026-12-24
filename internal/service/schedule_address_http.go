package service

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
)

const (
	routeProofPath         = "/internal/schedule-route-proof/v2"
	routeProofHeader       = "X-Orpheus-Route-Signature"
	routeProofDomain       = "orpheus.schedule.route-proof.response.v2\x00"
	routeRequestDomain     = "orpheus.schedule.route-proof.request.v2\x00"
	audienceRequestDomain  = "orpheus.schedule.audience.request.v1\x00"
	audienceResponseDomain = "orpheus.schedule.audience.response.v1\x00"
	addressPath            = "/internal/schedule-audience/v1"
	addressHeader          = "X-Orpheus-Schedule-Audience"
	addressBodyLimit       = 16384            // Provider's _post transport limit.
	addressTimeout         = 4 * time.Second  // Provider's whole request budget.
	addressRequestAge      = 15 * time.Second // Existing connector witness protocol.
)

// Overridden only by tests using a private, root-owned fixture.
var addressDirectory = "/run/orpheus-schedule-audience"

type scheduleAddressRequest struct {
	Schema           string `json:"schema"`
	RequestID        string `json:"request_id"`
	Challenge        string `json:"challenge"`
	InvocationID     string `json:"invocation_id"`
	AssignmentDigest string `json:"assignment_digest"`
	Connector        string `json:"connector"`
	Source           string `json:"source"`
	Chat             string `json:"chat"`
	Agent            string `json:"agent"`
	ActorNamespace   string `json:"actor_namespace"`
	ActorID          string `json:"actor_id"`
	ActorPrincipalID string `json:"actor_principal_id"`
	RequestedAt      string `json:"requested_at"`
}

type addressKeys struct {
	request, response, proof [32]byte
}

func addressKey(text string) ([32]byte, bool) {
	var key [32]byte
	if len(text) != 64 || strings.ToLower(text) != text {
		return key, false
	}
	_, err := hex.Decode(key[:], []byte(text))
	return key, err == nil && key != [32]byte{}
}

// Source comes from the authenticated connector, never a caller's path.
func readAddressKeys(source string, route bool) (addressKeys, bool) {
	var keys addressKeys
	secret := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
	if len(secret) < 32 || !occurrenceSource.MatchString(source) {
		return keys, false
	}
	files := map[string]*[32]byte{".request.key": &keys.request, ".response.key": &keys.response}
	if route {
		files[".proof.key"] = &keys.proof
	}
	for suffix, target := range files {
		raw, err := registryFile(addressDirectory, source+suffix)
		encoded := strings.TrimSuffix(string(raw), "\n")
		key, ok := addressKey(encoded)
		if err != nil || !ok || encoded == secret || hmac.Equal(key[:], []byte(secret)) {
			return addressKeys{}, false
		}
		*target = key
	}
	return keys, keys.request != keys.response && (!route || (keys.proof != keys.request && keys.proof != keys.response))
}

func addressMAC(key [32]byte, domain string, body []byte) string {
	return scheduleMAC(key[:], domain, body)
}

func scheduleMAC(key []byte, domain string, body []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, domain)
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

type addressWitness struct {
	lookup  func(string) *Runtime
	keys    func(string, bool) (addressKeys, bool)
	started time.Time
	mu      sync.Mutex
	seen    map[string]time.Time
}

// Consume the signed challenge and request ID even when later checks fail.
// No previous-process request can cross a restart.
func (a *addressWitness) reserve(q scheduleAddressRequest, now time.Time) bool {
	stamp, err := time.Parse(time.RFC3339Nano, q.RequestedAt)
	expires := stamp.Add(addressRequestAge)
	if err != nil || !strings.HasSuffix(q.RequestedAt, "Z") || stamp.Before(a.started) || stamp.After(now) || !now.Before(expires) {
		return false
	}
	return a.reserveUntil(q.RequestID, q.Challenge, expires, now)
}

func (a *addressWitness) reserveUntil(requestID, challenge string, expires, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, expiry := range a.seen {
		if !now.Before(expiry) {
			delete(a.seen, k)
		}
	}
	if !a.seen[requestID].IsZero() || !a.seen[challenge].IsZero() {
		return false
	}
	a.seen[requestID], a.seen[challenge] = expires, expires
	return true
}

func addressRequest(raw []byte) (scheduleAddressRequest, bool) {
	var q scheduleAddressRequest
	// The Provider protocol has no caller-supplied thread or aliases.
	if jsonv2.Unmarshal(raw, &q, jsonv2.RejectUnknownMembers(true)) != nil ||
		(q.Schema != "schedule_audience_request.v1" && q.Schema != "schedule_route_proof_request.v2") ||
		q.Connector != "mattermost" || !config.ValidID(q.Chat) || !config.ValidID(q.ActorID) ||
		!occurrenceSource.MatchString(q.Source) || q.Agent == "" || q.ActorNamespace == "" || q.RequestedAt == "" {
		return q, false
	}
	id, _ := uuid.Parse(q.RequestID)
	inv, _ := uuid.Parse(q.InvocationID)
	principal, err := strconv.ParseInt(q.ActorPrincipalID, 10, 64)
	_, challenge := addressKey(q.Challenge)
	_, digest := addressKey(q.AssignmentDigest)
	return q, id.String() == q.RequestID && id.Version() == 4 && id.Variant() == uuid.RFC4122 &&
		inv != uuid.Nil && inv.String() == q.InvocationID && err == nil && principal > 0 && strconv.FormatInt(principal, 10) == q.ActorPrincipalID &&
		challenge && digest
}

func registerSchedules(mux *http.ServeMux, logger *slog.Logger, lookup func(string) *Runtime) {
	h := &addressWitness{lookup: lookup, keys: readAddressKeys, started: time.Now(), seen: map[string]time.Time{}}
	mux.Handle("POST "+addressPath, h)
	mux.Handle("POST "+routeProofPath, h)
	mux.HandleFunc("POST "+deliveryAudiencePath, h.deliveryAudience)
	schedules, err := scheduleHandler(func(source string) *Engine {
		if rt := lookup(source); rt != nil {
			return rt.Engine
		}
		return nil
	})
	if err != nil && logger != nil {
		logger.Error("schedule witness disabled", "error", err)
	}
	if schedules != nil {
		const path = "POST /internal/schedules/{schedule}/occurrences/{occurrence}"
		mux.Handle(path, schedules)
		mux.Handle(path+"/assignment-request", schedules)
	}
}

func (a *addressWitness) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "close")
	deny := func() { http.Error(w, "schedule unconfirmed", http.StatusForbidden) }
	route := r.RequestURI == routeProofPath
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !peer.Addr().IsLoopback() || r.Method != http.MethodPost || (!route && r.RequestURI != addressPath) || r.Host != "localhost" ||
		r.ContentLength <= 0 || r.ContentLength > addressBodyLimit || len(r.TransferEncoding) != 0 ||
		len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values(routeProofHeader)) != 0 ||
		len(r.Header.Values(addressHeader)) != 1 || len(r.Header.Values("Content-Type")) != 1 ||
		r.Header.Get("Content-Type") != "application/json" || len(r.Header.Values("Content-Encoding")) != 0 {
		deny()
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, addressBodyLimit+1))
	q, ok := addressRequest(raw)
	if err != nil || int64(len(raw)) != r.ContentLength || !ok || (q.Schema == "schedule_route_proof_request.v2") != route {
		deny()
		return
	}
	rt := a.lookup(q.Source)
	if rt == nil || rt.Engine == nil || rt.Engine.SourceID != q.Source {
		deny()
		return
	}
	domain := audienceRequestDomain
	if route {
		domain = routeRequestDomain
	}
	keys, ok := a.keys(rt.Engine.SourceID, route)
	if !ok || !hmac.Equal([]byte(r.Header.Get(addressHeader)), []byte(addressMAC(keys.request, domain, raw))) || !a.reserve(q, time.Now()) {
		deny()
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), addressTimeout)
	defer cancel()
	observed, err := rt.confirmScheduleAddress(ctx, q)
	current, ok := a.keys(rt.Engine.SourceID, route)
	if err != nil || !ok || current != keys || ctx.Err() != nil {
		deny()
		return
	}
	payload := map[string]any{
		"request_id": q.RequestID, "challenge": q.Challenge, "invocation_id": q.InvocationID, "assignment_digest": q.AssignmentDigest,
		"delivery":    map[string]string{"connector": "mattermost", "source": q.Source, "chat": q.Chat, "thread": observed.root},
		"verified_at": time.Now().UTC(),
	}
	if route {
		if keys.proof == [32]byte{} || !config.ValidID(rt.Engine.Bot.ID) || rt.Engine.Bot.ID == q.ActorID {
			deny()
			return
		}
		payload["schema"] = "schedule_route_proof_response.v2"
		payload["agent"] = q.Agent
		payload["actor_namespace"] = q.ActorNamespace
		payload["actor"] = q.ActorID
		payload["principal"] = q.ActorPrincipalID
		payload["bot"] = rt.Engine.Bot.ID
		payload["policy_chat"] = q.Chat
		payload["mode"] = observed.mode
		payload["readers_sha256"] = observed.readerDigest
	} else {
		payload["schema"] = "schedule_audience_response.v1"
		payload["assignment_thread"] = observed.root
	}
	body, err := json.Marshal(payload)
	if err != nil {
		deny()
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if route {
		signature := ed25519.Sign(ed25519.NewKeyFromSeed(keys.proof[:]), append([]byte(routeProofDomain), body...))
		w.Header().Set(routeProofHeader, base64.RawURLEncoding.EncodeToString(signature))
	} else {
		w.Header().Set(addressHeader, addressMAC(keys.response, audienceResponseDomain, body))
	}
	_, _ = w.Write(body)
}
