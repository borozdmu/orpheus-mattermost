package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

type deliveryTeam struct{ localSource }

func (s deliveryTeam) TeamAudience(context.Context, string) ([]string, string, error) {
	return slices.Clone(s.audience), "team-one", nil
}

type deliveryFixture struct {
	engine       *Engine
	mm           *accessSource
	proof        acceptedScheduleDelivery
	reg          registeredOccurrence
	handler      http.Handler
	run          api.Run
	keys         addressKeys
	request      deliveryEvidenceRequest
	ownerAccount atomic.Int64
	refuseLookup atomic.Bool
}

func (f *deliveryFixture) directory(t *testing.T) {
	t.Helper()
	t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			ID     string `json:"request_id"`
			Params struct {
				IDs      []string `json:"external_ids"`
				Accounts map[string]int64
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		users := map[string]int64{f.reg.Actor: f.ownerAccount.Load(), strings.Repeat("b", 26): 2, strings.Repeat("f", 26): 3}
		var result any
		switch req.Method {
		case "external.resolve_audience_accounts":
			if f.refuseLookup.Load() {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "request_id": req.ID,
					"error": map[string]string{"code": "agent_access_denied"}})
				return
			}
			accounts := map[string]int64{}
			for _, id := range req.Params.IDs {
				accounts[id] = users[id]
			}
			result = accounts
		case "external.confirm_audience":
			accounts := map[string]int64{}
			for id := range req.Params.Accounts {
				accounts[id] = users[id]
			}
			result = len(accounts) > 0 && maps.Equal(req.Params.Accounts, accounts)
		default:
			t.Error("unexpected directory operation", req.Method)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "request_id": req.ID, "result": result})
	}))
	t.Cleanup(server.Close)
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", server.URL)
	accountDirectoryHTTP = server.Client()
}

func deliveryTestKey(n byte) [32]byte {
	var k [32]byte
	for i := range k {
		k[i] = byte(i)
	}
	k[0] = n
	return k
}

func (f *deliveryFixture) publish(t *testing.T, proof acceptedScheduleDelivery) string {
	t.Helper()
	raw, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	return putScheduleFile(t, deliveryObservationDir, f.proof.OccurrenceID+".json", raw)
}

func newDeliveryFixture(t *testing.T, kind string, workspace, schedule, occurrence uuid.UUID, slot time.Time) *deliveryFixture {
	t.Helper()
	scheduleTestFiles(t)
	old := deliveryObservationDir
	deliveryObservationDir = t.TempDir()
	t.Cleanup(func() { deliveryObservationDir = old })
	e, initial, mm, p := scheduledParticipants(t, "mark")
	p.Schedule, p.Occurrence, p.WorkspaceID = schedule, occurrence, workspace
	p.Slot = slot.UTC().Truncate(time.Microsecond)
	p.AuthorizedAt = time.Now().UTC()
	p.ValidUntil = p.AuthorizedAt.Add(time.Minute)
	p.Actor, p.Principal, p.RootID = strings.Repeat("a", 26), "1", strings.Repeat("d", 26)
	mm.posts[0].ID, mm.posts[0].UserID = p.RootID, p.Actor
	mm.bot = strings.Repeat("z", 26)
	e.Bot.ID = mm.bot
	mm.channel.Type, mm.channel.TeamID = kind, strings.Repeat("t", 26)
	w := &e.Config.Workflows[0]
	w.DirectMessages, w.GroupMessages, w.PublicTeamAudience = true, true, true
	w.Mattermost.BaseURL = "https://mm.example.test"
	w.Access.BotID = mm.bot
	w.IncludeIDs = nil
	w.Access.IdentityProjection.Subjects = nil
	e.SourceID = w.Mattermost.Source(e.Bot.ID)
	p.Source = e.SourceID
	mm.audience = []string{p.Actor}
	if kind != "D" {
		mm.audience = append(mm.audience, strings.Repeat("b", 26))
	}
	mm.audience = append(mm.audience, mm.bot)
	e.MM = deliveryTeam{localSource{mm}}
	space, meta := participantLaunch(p)
	f := &deliveryFixture{engine: e, mm: mm, reg: p, keys: addressKeys{request: deliveryTestKey(14), response: deliveryTestKey(15)}}
	f.ownerAccount.Store(1)
	f.directory(t)
	putScheduleFile(t, scheduleRegistryDir, "caller.key", []byte(strings.Repeat("c", 32)))
	putScheduleFile(t, scheduleRegistryDir, p.Schedule.String()+".json", participantRecord(p))
	prefix := p.Source + "." + p.WorkspaceID.String() + "."
	for name, k := range map[string][32]byte{
		p.Source + ".request.key": deliveryTestKey(1), p.Source + ".response.key": deliveryTestKey(2), p.Source + ".proof.key": deliveryTestKey(3),
		prefix + "delivery.request.key": f.keys.request, prefix + "delivery.response.key": f.keys.response,
	} {
		putScheduleFile(t, addressDirectory, name, []byte(hex.EncodeToString(k[:])))
	}
	scope := agentcontract.OccurrenceWitnessConfig{Source: p.Source, WorkspaceID: p.WorkspaceID.String(), KeyID: "issuer", Key: deliveryTestKey(4)}
	putScheduleFile(t, addressDirectory, prefix+"issuer.witness.key", scope.Key[:])
	f.handler = (&Runtime{Engine: e}).Handler()
	access, err := e.scheduleWitness(t.Context(), p, time.Now())
	if err != nil {
		t.Fatal("initial assignment", err)
	}
	raw, task := participantSession(t, p, access, space, meta)
	if !p.coreSession(t.Context(), e, raw) {
		t.Fatal("unconfirmed Core request")
	}
	srv := httptest.NewServer(f.handler)
	defer srv.Close()
	if _, err = agentcontract.ConfirmOccurrence(t.Context(), srv.Client(), srv.URL+"/internal/audience/confirm", strings.Repeat("a", 32), task, scope); err != nil {
		t.Fatal("signed occurrence confirmation", err)
	}
	sid, rid := uuid.New(), uuid.New()
	f.run = api.Run{ID: rid, SessionID: sid, Status: api.RunStatusCompleted, FinishedAt: new(time.Now().UTC()),
		FinalMessage: &api.Message{ID: uuid.New(), SessionID: sid, RunID: rid, Role: api.Assistant, Text: "synthetic reply"}}
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/sessions/"+f.run.SessionID.String()+"/runs/"+f.run.ID.String()) {
			http.Error(w, "unknown run", 404)
			return
		}
		_ = json.NewEncoder(w).Encode(f.run)
	}))
	t.Cleanup(core.Close)
	e.API, err = orpheus.New(config.Config{Orpheus: config.Endpoint{BaseURL: core.URL}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	f.proof = acceptedScheduleDelivery{ScheduleID: p.Schedule.String(), OccurrenceID: p.Occurrence.String(), Source: p.Source, DispatchKey: p.DispatchKey.String(),
		DispatchSHA256: strings.Repeat("3", 64), WorkspaceID: p.WorkspaceID.String(), RegistrationSHA256: strings.Repeat("1", 64), TargetSHA256: strings.Repeat("2", 64), IntentSHA256: strings.Repeat("3", 64), ScheduledAt: p.Slot.Format(deliverySlotFormat),
		AssignmentDigest: task.Confirmation.Digest, SessionID: sid.String(), RunID: rid.String(), AuthorizedAt: now, ValidUntil: now.Add(30 * time.Second)}
	f.publish(t, f.proof)
	payload, _ := json.Marshal([]string{scheduleFingerprint([]byte(f.run.FinalMessage.Text)), scheduleFingerprint([]byte("[]"))})
	f.request = deliveryEvidenceRequest{Schema: "schedule_delivery_evidence_request.v1", Stage: "send", WorkspaceID: p.WorkspaceID.String(), ScheduleID: p.Schedule.String(), OccurrenceID: p.Occurrence.String(), PayloadSHA256: scheduleFingerprint(payload)}
	t.Cleanup(func() {
		if len(initial.attempts) != 0 || mm.calls != 0 {
			t.Error("audience check submitted a task or a post")
		}
	})
	return f
}

func testDeliveryMAC(key [32]byte, direction string, raw []byte) string {
	m := hmac.New(sha256.New, key[:])
	_, _ = m.Write(append([]byte("orpheus.schedule-delivery.audience."+direction+".v1\x00"), raw...))
	return hex.EncodeToString(m.Sum(nil))
}

// Recreate the receiver with only its configuration and external clients.
// Neither admission nor the Box publication runs a second time.
func (f *deliveryFixture) restart() {
	e := f.engine
	f.engine = &Engine{Bot: e.Bot, MM: e.MM, Config: e.Config, SourceID: e.SourceID, API: e.API}
	f.handler = (&Runtime{Engine: f.engine}).Handler()
}

func (f *deliveryFixture) next() deliveryEvidenceRequest {
	q := f.request
	q.RequestID = uuid.NewString()
	q.Challenge = scheduleFingerprint([]byte(uuid.NewString()))
	return q
}

func (f *deliveryFixture) ask(t *testing.T, q deliveryEvidenceRequest, want int, change func(*http.Request)) {
	t.Helper()
	raw, _ := json.Marshal(q)
	req := httptest.NewRequest(http.MethodPost, deliveryAudiencePath, bytes.NewReader(raw))
	req.Host, req.RemoteAddr = "localhost", "127.0.0.1:7766"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(deliveryAudienceHeader, testDeliveryMAC(f.keys.request, "request", raw))
	if change != nil {
		change(req)
	}
	out := httptest.NewRecorder()
	f.handler.ServeHTTP(out, req)
	if out.Code != want || out.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("got %d, want %d", out.Code, want)
	}
	if want != 200 {
		if out.Body.String() != "schedule unconfirmed\n" || out.Header().Get(deliveryAudienceHeader) != "" {
			t.Fatal("private evidence in denial")
		}
		return
	}
	var reply struct {
		RequestID  string `json:"request_id"`
		Challenge  string
		RequestSHA string `json:"request_sha256"`
		Expires    int64  `json:"expires_at"`
		Claims     struct {
			Denial              string
			RunID               string `json:"run_id"`
			Topic               string
			Complete            bool
			Route               map[string]string
			Owner               deliveryReader
			Readers, Recipients []deliveryReader
		}
	}
	body := out.Body.Bytes()
	if json.Unmarshal(body, &reply) != nil || out.Header().Get(deliveryAudienceHeader) != testDeliveryMAC(f.keys.response, "response", body) ||
		reply.RequestID != q.RequestID || reply.Challenge != q.Challenge || reply.RequestSHA != scheduleFingerprint(raw) || reply.Expires <= time.Now().Unix() || reply.Expires > f.proof.ValidUntil.Unix() {
		t.Fatal("invalid signed response")
	}
	c := reply.Claims
	if f.refuseLookup.Load() {
		if c.Denial != "agent_access_denied" || c.RunID != f.proof.RunID || c.Topic != f.reg.RootID ||
			c.Owner.ID != f.reg.Actor || c.Complete || c.Readers != nil || c.Recipients != nil ||
			bytes.Contains(body, []byte(f.run.FinalMessage.Text)) {
			t.Fatal("refusal must bind the accepted run without authorizing any audience")
		}
		return
	}
	if !c.Complete || c.Route["topic"] != f.reg.RootID || c.Route["bot"] != f.mm.bot || c.Route["chat"] != f.reg.Chat || c.Owner.ID != f.reg.Actor ||
		!slices.Equal(c.Readers, c.Recipients) || len(c.Readers) != len(f.mm.audience)-1 || c.Readers[0] != c.Owner || bytes.Contains(body, []byte(f.run.FinalMessage.Text)) {
		t.Fatal("wrong readers, owner, thread or payload disclosure")
	}
}

func TestScheduleDeliveryAudience(t *testing.T) {
	for _, kind := range []string{"D", "P", "G", "O"} {
		t.Run(kind, func(t *testing.T) {
			f := newDeliveryFixture(t, kind, uuid.New(), uuid.New(), uuid.New(), time.Now().Add(-time.Hour))
			f.ask(t, f.next(), 200, nil)
			f.restart()
			q := f.next()
			f.ask(t, q, 200, nil)
			f.ask(t, q, 403, nil)
			replay := f.next()
			replay.Challenge = q.Challenge
			f.ask(t, replay, 403, nil)
			other := f.next()
			other.RequestID = q.RequestID
			f.ask(t, other, 403, nil)
			// Replace one recipient, preserving the number of readers.
			i := len(f.mm.audience) - 2
			id := f.mm.audience[i]
			f.mm.audience[i] = strings.Repeat("f", 26)
			f.ask(t, f.next(), 403, nil)
			f.mm.audience[i] = id
			f.ownerAccount.Store(77)
			f.ask(t, f.next(), 403, nil)
			f.ownerAccount.Store(1)
			f.mm.posts[0].DeleteAt = 1
			f.ask(t, f.next(), 403, nil)
			f.mm.posts[0].DeleteAt = 0
			f.ask(t, f.next(), 200, nil)
		})
	}
}

func TestScheduleDeliverySignedRefusal(t *testing.T) {
	f := newDeliveryFixture(t, "P", uuid.New(), uuid.New(), uuid.New(), time.Now().Add(-time.Hour))
	f.refuseLookup.Store(true)
	f.ask(t, f.next(), 200, nil)
	f.refuseLookup.Store(false)
	f.mm.fail = true
	f.ask(t, f.next(), 403, nil)
	f.mm.fail = false
	f.ask(t, f.next(), 200, nil)
}

func TestScheduleDeliveryBindsAcceptanceAndResult(t *testing.T) {
	f := newDeliveryFixture(t, "P", uuid.New(), uuid.New(), uuid.New(), time.Now().Add(-time.Hour))
	f.restart()
	refuse := func() { t.Helper(); f.ask(t, f.next(), 403, nil) }
	for _, change := range []func(*acceptedScheduleDelivery){
		func(p *acceptedScheduleDelivery) { p.ValidUntil = time.Now().UTC() },
		func(p *acceptedScheduleDelivery) { p.DispatchKey = uuid.NewString() },
		func(p *acceptedScheduleDelivery) { p.AssignmentDigest = strings.Repeat("8", 64) },
		func(p *acceptedScheduleDelivery) { p.RunID = uuid.NewString() },
		func(p *acceptedScheduleDelivery) { p.FileJobID = uuid.NewString() },
		func(p *acceptedScheduleDelivery) { p.WorkspaceID = uuid.NewString() },
		func(p *acceptedScheduleDelivery) { p.Source = strings.Repeat("1", 32) },
		func(p *acceptedScheduleDelivery) { p.ScheduledAt = time.Now().UTC().Format(deliverySlotFormat) },
	} {
		p := f.proof
		change(&p)
		f.publish(t, p)
		refuse()
	}
	file := f.publish(t, f.proof)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	refuse()
	f.publish(t, f.proof)
	q := f.next()
	q.Stage = "read"
	f.ask(t, q, 403, nil)
	f.ask(t, f.next(), 403, func(r *http.Request) { r.Header.Set(deliveryAudienceHeader, strings.Repeat("0", 64)) })
	f.ask(t, f.next(), 403, func(r *http.Request) { r.Header.Add(deliveryAudienceHeader, r.Header.Get(deliveryAudienceHeader)) })
	f.ask(t, f.next(), 403, func(r *http.Request) { r.RemoteAddr = "192.0.2.1:1234" })
	f.run.CancelRequestedAt = new(time.Now())
	refuse()
	f.run.CancelRequestedAt = nil
	f.run.FinalMessage.Text = "other"
	refuse()
	f.run.FinalMessage.Text = "synthetic reply"
	f.run.FinalMessage.RunID = uuid.New()
	refuse()
	f.run.FinalMessage.RunID = f.run.ID
	f.ask(t, f.next(), 200, nil)
	p := f.reg
	p.RootID = strings.Repeat("w", 26)
	putScheduleFile(t, scheduleRegistryDir, p.Schedule.String()+".json", participantRecord(p))
	refuse()
	putScheduleFile(t, scheduleRegistryDir, p.Schedule.String()+".json", participantRecord(f.reg))
	f.mm.fail = true
	refuse()
	f.mm.fail = false
	f.ask(t, f.next(), 200, nil)
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("x", 32))
	refuse()
}
