package service

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

type activeScheduleCore struct {
	*accessAPI
	live conversation.Run
}

func (c *activeScheduleCore) Run(context.Context, string, string) (conversation.Run, error) {
	return c.live, nil
}

func addressFixture(t *testing.T, agent string) (*addressWitness, *activeScheduleCore, *accessSource, scheduleAddressRequest, addressKeys) {
	t.Helper()
	return addressFixtureOfType(t, agent, "P")
}
func addressFixtureOfType(t *testing.T, agent, kind string) (*addressWitness, *activeScheduleCore, *accessSource, scheduleAddressRequest, addressKeys) {
	t.Helper()
	corporateDirectory(t)
	e, stub, mm, _, key, w := protectedFixture(t)
	w.ParticipantRouting = true
	w.PrivateChannels = true
	w.DirectMessages = true
	w.GroupMessages = true
	mm.channel.Type = kind
	w.AgentID = agent
	w.Services = []string{"kord"}
	w.Access.VerifyAccountCards = true
	w.Access.ScopeContext = map[string]any{"agent_id": agent, "policy_space_id": "participants"}
	w.Access.IdentityProjection.ActorField = "actor_user_id"
	w.Access.IdentityProjection.AudienceField = "reader_user_ids"
	key.Source = w.Mattermost.Source(e.Bot.ID)
	e.SourceID = key.Source
	e.Config.Workflows[0] = w
	env := input("initial")
	env.Source, env.Workflow, env.Channel, env.Root = key.Source, key.Workflow, key.Channel, key.Root
	env.Anchor = strings.Repeat("m", 26)
	env.TriggerIDs = []string{env.Anchor}
	env.Revision, env.Request.BotID = w.EffectiveRevision, e.Bot.ID
	mm.posts[0].ID, mm.posts[0].RootID = env.Anchor, key.Root
	var err error
	env.AccessContext, env.AccessProof, err = e.admission(t.Context(), w, key, env, mm.posts)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an active invocation more than two hours old.
	env.AccessContext.ContextObservedAt = time.Now().Add(-3 * time.Hour)
	msg := []conversation.InputMessage{{Text: "private test question"}}
	if err = corporateAssignment(&pending{Workflow: w, Envelope: env, Messages: msg}); err != nil {
		t.Fatal(err)
	}
	if _, err = stub.Submit(t.Context(), w, env, msg, "", "", ""); err != nil {
		t.Fatal(err)
	}
	session := &stub.snapshot.Sessions[0]
	session.ExternalKey = key.External()
	core := &activeScheduleCore{accessAPI: stub, live: session.Runs[0]}
	e.API = core
	rt := &Runtime{Engine: e, active: map[conversation.Key]int{key: 1}}
	a, err := agentcontract.Decode(*env.AccessContext.Assignment)
	if err != nil {
		t.Fatal(err)
	}
	keys := addressKeys{request: [32]byte{1}, response: [32]byte{2}, proof: [32]byte{3}}
	witness := &addressWitness{started: time.Now().Add(-time.Minute), seen: map[string]time.Time{}, lookup: func(string) *Runtime { return rt }, keys: func(string, bool) (addressKeys, bool) { return keys, true }}
	q := scheduleAddressRequest{
		Schema: "schedule_audience_request.v1", RequestID: uuid.NewString(), Challenge: strings.Repeat("e", 64),
		InvocationID: a.InvocationID.String(), AssignmentDigest: a.Confirmation.Digest, Connector: "mattermost",
		Source: key.Source, Chat: key.Channel, Agent: agent, ActorNamespace: a.Author.Namespace, ActorID: a.Author.ID,
		ActorPrincipalID: a.Author.PrincipalID, RequestedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	mm.fail = true
	return witness, core, mm, q, keys
}

func testAddressMAC(key [32]byte, direction string, raw []byte) string {
	m := hmac.New(sha256.New, key[:])
	_, _ = m.Write(append([]byte("orpheus.schedule.audience."+direction+".v1\x00"), raw...))
	return hex.EncodeToString(m.Sum(nil))
}

func askAddress(h http.Handler, key [32]byte, q scheduleAddressRequest, change func(*http.Request)) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(q)
	request := httptest.NewRequest(http.MethodPost, addressPath, bytes.NewReader(raw))
	request.Host = "localhost"
	request.RemoteAddr = "127.0.0.1:38300"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(addressHeader, testAddressMAC(key, "request", raw))
	if change != nil {
		change(request)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, request)
	return rec
}

func TestScheduleAddressNativeThread(t *testing.T) {
	for _, agent := range []string{"devkord", "mark", "counsel", "finance", "cxassist"} {
		t.Run(agent, func(t *testing.T) {
			h, core, mm, q, k := addressFixture(t, agent)
			reads := mm.reads
			rec := askAddress(h, k.request, q, nil)
			raw := rec.Body.Bytes()
			var answer map[string]any
			if rec.Code != 200 || rec.Header().Get(addressHeader) != testAddressMAC(k.response, "response", raw) || json.Unmarshal(raw, &answer) != nil {
				t.Fatalf("witness refused %d", rec.Code)
			}
			route, ok := answer["delivery"].(map[string]any)
			if !ok || len(answer) != 8 || len(route) != 4 || route["connector"] != "mattermost" || route["source"] != q.Source || route["chat"] != q.Chat ||
				route["thread"] != mm.posts[0].RootID || answer["assignment_thread"] != route["thread"] ||
				answer["schema"] != "schedule_audience_response.v1" || answer["request_id"] != q.RequestID || answer["challenge"] != q.Challenge ||
				answer["invocation_id"] != q.InvocationID || answer["assignment_digest"] != q.AssignmentDigest ||
				bytes.Contains(raw, []byte("private test question")) || mm.reads != reads || mm.calls != 0 || len(core.attempts) != 1 {
				t.Fatal("wrong proof or side effect")
			}
			if _, err := time.Parse(time.RFC3339Nano, answer["verified_at"].(string)); err != nil {
				t.Fatal(err)
			}
			other := q
			other.RequestID = uuid.NewString()
			if askAddress(h, k.request, other, nil).Code != 403 {
				t.Fatal("replayed challenge")
			}
			other.RequestID, other.Challenge = q.RequestID, strings.Repeat("c", 64)
			if askAddress(h, k.request, other, nil).Code != 403 {
				t.Fatal("replayed id")
			}
			h.started, h.seen = time.Now(), map[string]time.Time{}
			if askAddress(h, k.request, q, nil).Code != 403 {
				t.Fatal("request from previous process")
			}
		})
	}
}

func TestScheduleAddressBoundToCurrentAssignment(t *testing.T) {
	for _, what := range []string{"wrong-key", "foreign", "duplicate-header", "thread", "channel", "source", "agent", "actor", "namespace", "principal", "invocation", "digest", "expired", "cancelled", "completed", "changed-run", "undelivered", "rotated", "tamper", "expired-run"} {
		t.Run(what, func(t *testing.T) {
			h, core, _, q, k := addressFixture(t, "finance")
			session := &core.snapshot.Sessions[0]
			change := func(*http.Request) {}
			switch what {
			case "wrong-key":
				k.request = k.response
			case "foreign":
				change = func(r *http.Request) { r.RemoteAddr = "10.1.1.1:8090" }
			case "duplicate-header":
				change = func(r *http.Request) { r.Header.Add(addressHeader, r.Header.Get(addressHeader)) }
			case "thread":
				session.ExternalKey += "other"
			case "channel":
				q.Chat = strings.Repeat("q", 26)
			case "source":
				q.Source = strings.Repeat("b", 32)
			case "agent":
				q.Agent = "mark"
			case "actor":
				q.ActorID = strings.Repeat("t", 26)
			case "namespace":
				q.ActorNamespace = "mattermost:other"
			case "principal":
				q.ActorPrincipalID = "43"
			case "invocation":
				q.InvocationID = uuid.NewString()
			case "digest":
				q.AssignmentDigest = strings.Repeat("f", 64)
			case "expired":
				q.RequestedAt = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
			case "cancelled":
				core.live.CancelRequested = true
			case "completed":
				core.live.Status = "completed"
			case "changed-run":
				core.live.ID = uuid.NewString()
			case "undelivered":
				session.Messages[0].Delivery = "rejected"
			case "rotated":
				n := 0
				h.keys = func(string, bool) (addressKeys, bool) { n++; return k, n == 1 }
			case "tamper":
				session.Messages[0].Metadata = bytes.ReplaceAll(session.Messages[0].Metadata, []byte("private test question"), []byte("forged"))
			case "expired-run":
				before := time.Now().Add(-time.Hour)
				core.live.DeadlineAt = &before
			}
			rec := askAddress(h, k.request, q, change)
			if rec.Code != 403 || rec.Header().Get(addressHeader) != "" || rec.Body.String() != "schedule unconfirmed\n" {
				t.Fatal("unsafe proof or disclosure")
			}
		})
	}
}

func TestScheduleAddressReplayRace(t *testing.T) {
	h, _, _, q, k := addressFixture(t, "cxassist")
	raw, _ := json.Marshal(q)
	for _, suffix := range []string{`,"agent":"cxassist"}`, `,"thread":"other"}`, `,"Actor_Id":"extra"}`} {
		if _, ok := addressRequest(append(bytes.TrimSuffix(raw, []byte("}")), suffix...)); ok {
			t.Fatal("accepted additional fields")
		}
	}
	var wg sync.WaitGroup
	results := make(chan int, 8)
	for range cap(results) {
		wg.Go(func() { results <- askAddress(h, k.request, q, nil).Code })
	}
	wg.Wait()
	close(results)
	n := 0
	for status := range results {
		if status == 200 {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("expected one response, got %d", n)
	}
}

func TestScheduleRouteProofFromOriginalAssignment(t *testing.T) {
	for _, kind := range []string{"D", "P", "G"} {
		t.Run(kind, func(t *testing.T) {
			h, core, mm, q, keys := addressFixtureOfType(t, "finance", kind)
			q.Schema = "schedule_route_proof_request.v2"
			reads := mm.reads
			send := func(q scheduleAddressRequest, domain, path string) *httptest.ResponseRecorder {
				raw, _ := json.Marshal(q)
				return askAddress(h, keys.request, q, func(r *http.Request) {
					r.RequestURI = path
					mac := hmac.New(sha256.New, keys.request[:])
					mac.Write(append([]byte(domain), raw...))
					r.Header.Set(addressHeader, hex.EncodeToString(mac.Sum(nil)))
				})
			}
			const domain = "orpheus.schedule.route-proof.request.v2\x00"
			if send(q, domain, addressPath).Code != 403 || send(q, audienceRequestDomain, routeProofPath).Code != 403 {
				t.Fatal("wrong API accepted")
			}
			r := send(q, domain, routeProofPath)
			data := r.Body.Bytes()
			if r.Code != 200 {
				t.Fatalf("route refused: %d", r.Code)
			}
			key := ed25519.NewKeyFromSeed(keys.proof[:]).Public().(ed25519.PublicKey)
			signature, err := base64.RawURLEncoding.DecodeString(r.Header().Get("X-Orpheus-Route-Signature"))
			if err != nil || !ed25519.Verify(key, append([]byte("orpheus.schedule.route-proof.response.v2\x00"), data...), signature) || r.Header().Get(addressHeader) != "" {
				t.Fatal("unconfirmed route signature")
			}
			var body map[string]any
			if json.Unmarshal(data, &body) != nil || len(body) != 15 || body["schema"] != "schedule_route_proof_response.v2" ||
				body["request_id"] != q.RequestID || body["challenge"] != q.Challenge || body["assignment_digest"] != q.AssignmentDigest ||
				body["invocation_id"] != q.InvocationID || body["actor"] != q.ActorID || body["principal"] != q.ActorPrincipalID ||
				body["actor_namespace"] != q.ActorNamespace || body["bot"] != mm.bot || body["policy_chat"] != q.Chat ||
				body["readers_sha256"] != scheduleFingerprint([]byte("[42]")) || body["agent"] != q.Agent ||
				(kind == "D" && body["mode"] != "direct") || (kind != "D" && body["mode"] != "group") {
				t.Fatal("invalid schedule owner or recipients")
			}
			delivery, ok := body["delivery"].(map[string]any)
			if !ok || len(delivery) != 4 || delivery["connector"] != "mattermost" || delivery["thread"] != mm.posts[0].RootID || delivery["source"] != q.Source || delivery["chat"] != q.Chat {
				t.Fatal("unconfirmed route")
			}
			if mm.reads != reads || mm.calls != 0 || len(core.attempts) != 1 || bytes.Contains(data, []byte("private test question")) {
				t.Fatal("unnecessary operation or disclosure")
			}
			if send(q, domain, routeProofPath).Code != 403 {
				t.Fatal("repeated proof request")
			}
			q.Challenge = strings.Repeat("b", 64)
			q.RequestID = uuid.NewString()
			core.live.Status = "cancelled"
			if send(q, domain, routeProofPath).Code != 403 {
				t.Fatal("cancelled request confirmed")
			}
		})
	}
}

func TestScheduleAddressFilesAndRestart(t *testing.T) {
	scheduleTestFiles(t)
	h, _, _, q, keys := addressFixtureOfType(t, "mark", "D")
	rt := h.lookup(q.Source)
	first := rt.Handler()
	q.RequestedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if askAddress(first, keys.request, q, nil).Code != 403 {
		t.Fatal("address disclosed before enrollment")
	}
	requestPath := putScheduleFile(t, addressDirectory, q.Source+".request.key", []byte(hex.EncodeToString(keys.request[:])))
	putScheduleFile(t, addressDirectory, q.Source+".response.key", []byte(hex.EncodeToString(keys.response[:])))
	proofPath := putScheduleFile(t, addressDirectory, q.Source+".proof.key", []byte(hex.EncodeToString(keys.proof[:])))
	if actual, ok := readAddressKeys(q.Source, true); !ok || actual != keys {
		t.Fatal("separate keys not loaded")
	}
	if askAddress(first, keys.request, q, nil).Code != 200 {
		t.Fatal("confirmed personal thread refused")
	}
	restarted := rt.Handler()
	if askAddress(restarted, keys.request, q, nil).Code != 403 {
		t.Fatal("accepted a challenge issued before restart")
	}
	q.RequestedAt = time.Now().UTC().Format(time.RFC3339Nano)
	q.RequestID, q.Challenge = uuid.NewString(), strings.Repeat("c", 64)
	if askAddress(restarted, keys.request, q, nil).Code != 200 {
		t.Fatal("active assignment lost on listener restart")
	}
	if err := os.Chmod(requestPath, 0644); err != nil {
		t.Fatal(err)
	}
	if _, ok := readAddressKeys(q.Source, false); ok {
		t.Fatal("unsafe key mode")
	}
	if err := os.Chmod(requestPath, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(proofPath, []byte(hex.EncodeToString(keys.request[:])), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := readAddressKeys(q.Source, true); ok {
		t.Fatal("same key used by different parties")
	}
}
