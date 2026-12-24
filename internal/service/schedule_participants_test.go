package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

func scheduledParticipants(t *testing.T, agent string) (*Engine, *accessAPI, *accessSource, registeredOccurrence) {
	t.Helper()
	corporateDirectory(t)
	e, core, mm, _, key, w := protectedFixture(t)
	w.ParticipantRouting = true
	w.PrivateChannels = true
	w.AgentID = agent
	w.Services = []string{"kord"}
	w.Access.VerifyAccountCards = true
	w.Access.ScopeContext = map[string]any{"agent_id": agent, "policy_space_id": "participants"}
	w.Access.IdentityProjection.ActorField = "actor_user_id"
	w.Access.IdentityProjection.AudienceField = "reader_user_ids"
	e.SourceID = w.Mattermost.Source(e.Bot.ID)
	e.Config.Workflows[0] = w
	e.MM = localSource{mm}
	root := &mm.posts[0]
	root.ID = key.Root
	root.RootID = ""
	root.ChannelID = key.Channel
	root.CreateAt = time.Now().Add(-time.Hour).UnixMilli()
	now := time.Now().UTC()
	return e, core, mm, registeredOccurrence{
		Schedule: uuid.New(), Occurrence: uuid.New(), WorkspaceID: uuid.New(), DispatchKey: uuid.New(), Source: e.SourceID, Agent: agent, Actor: root.UserID, Principal: "42", Slot: now.Add(-time.Hour),
		AuthorizedAt: now.Add(-time.Minute), ValidUntil: now.Add(4 * time.Minute), AudienceMode: "participants", RootID: root.ID, Chat: key.Channel, RenderedPrefix: "Префикс\n", Text: "Ход проверки", CoreLaunch: &coreLaunch{Profile: "test", Template: "test"},
	}
}

func TestScheduleParticipantsNewRunHasCurrentAudienceAndRealThread(t *testing.T) {
	for _, agent := range []string{"devkord", "finance", "mark", "counsel", "cxassist"} {
		t.Run(agent, func(t *testing.T) {
			e, core, mm, p := scheduledParticipants(t, agent)
			check := func(count int) agentcontract.Assignment {
				access, err := e.scheduleWitness(t.Context(), p, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				a, err := agentcontract.Decode(*access.Assignment)
				if err != nil || !p.matches(a, time.Now()) || len(a.Readers) != count || a.Verify(strings.Repeat("a", 32), time.Now()) != nil || access.AllowedInputSubjects == nil || len(*access.AllowedInputSubjects) != 0 {
					t.Fatal("unconfirmed scheduled run", err)
				}
				return a
			}
			prev := check(1)
			mm.audience = append(mm.audience, "nnnnnnnnnnnnnnnnnnnnnnnnnn")
			p.Occurrence = uuid.New()
			next := check(2)
			if p.matches(prev, time.Now()) || next.Confirmation.Digest == prev.Confirmation.Digest {
				t.Fatal("prior admission reused")
			}
			if len(core.attempts) != 0 {
				t.Fatal("unsolicited task")
			}
			refuse := func(p registeredOccurrence) {
				if _, err := e.scheduleWitness(t.Context(), p, time.Now()); err == nil {
					t.Fatal("untrusted occurrence accepted")
				}
			}
			q := p
			q.Principal = "77"
			refuse(q)
			q = p
			q.RootID = strings.Repeat("w", 26)
			refuse(q)
			q = p
			q.ValidUntil = time.Now()
			refuse(q)
			q = p
			q.ReadersDigest = strings.Repeat("a", 64)
			refuse(q)
			q = p
			q.Chat = strings.Repeat("x", 26)
			refuse(q)
			q = p
			q.AuthorizedAt = time.Now().Add(time.Minute)
			refuse(q)
			mm.posts[0].DeleteAt = 1
			refuse(p)
		})
	}
}

func TestScheduleDirectOnlyAuthenticatedOwnerAndAgent(t *testing.T) {
	for _, agent := range []string{"devkord", "finance", "mark", "counsel", "cxassist"} {
		t.Run(agent, func(t *testing.T) {
			e, core, mm, p := scheduledParticipants(t, agent)
			e.Config.Workflows[0].DirectMessages = true
			mm.channel.Type = "D"
			access, err := e.scheduleWitness(t.Context(), p, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			a, err := agentcontract.Decode(*access.Assignment)
			if err != nil || !p.matches(a, time.Now()) || len(a.Readers) != 1 || a.Readers[0].ID != p.Actor || a.Readers[0].PrincipalID != p.Principal {
				t.Fatal("wrong personal owner", err)
			}
			deny := func(candidate registeredOccurrence) {
				t.Helper()
				if _, err := e.scheduleWitness(t.Context(), candidate, time.Now()); err == nil {
					t.Fatal("unconfirmed direct recipient")
				}
			}
			q := p
			q.Principal = "77"
			deny(q)
			q = p
			q.Actor = strings.Repeat("n", 26)
			deny(q)
			q = p
			q.RootID = strings.Repeat("x", 26)
			deny(q)
			q = p
			q.Chat = strings.Repeat("y", 26)
			deny(q)
			mm.posts[0].ChannelID = strings.Repeat("w", 26)
			deny(p)
			mm.posts[0].ChannelID = p.Chat
			for _, members := range [][]string{{e.Bot.ID}, {p.Actor}, {e.Bot.ID, p.Actor, strings.Repeat("n", 26)}, {e.Bot.ID, strings.Repeat("n", 26)}, {e.Bot.ID, e.Bot.ID}} {
				mm.audience = members
				deny(p)
			}
			mm.audience = []string{e.Bot.ID, p.Actor}
			mm.fail = true
			deny(p)
			if len(core.attempts) != 0 {
				t.Fatal("unrequested task")
			}
		})
	}
}

// Space keeps the owner in the private context. Its public message metadata
// has no owner and carries the original UTC slot, including on later runs.
func participantLaunch(p registeredOccurrence) (string, map[string]any) {
	pin := p.CoreLaunch
	pin.Operator = api.ScheduleAgentBinding{InstanceID: uuid.NewString(), GenerationID: uuid.NewString(), OperatorBindingID: uuid.NewString(), DeploymentID: uuid.NewString(), PolicyAgent: p.Agent, KeyID: "issuer"}
	meta := map[string]any{"source": "orpheus_space", "schedule_id": p.Schedule, "occurrence_id": p.Occurrence, "scheduled_at": p.Slot, "timezone": "UTC",
		"last_successful_run": map[string]any{"scheduled_at": p.Slot.Add(-time.Hour), "finished_at": p.Slot.Add(-time.Minute)}}
	contextText, _ := json.Marshal(map[string]any{"version": "private-v1", "owner_email": "provider:" + p.WorkspaceID.String() + ":" + p.Principal, "agent": pin.Operator.GenerationID, "workspace": p.WorkspaceID, "binding_id": uuid.New(), "schedule_revision": "first", "schedule_id": p.Schedule, "occurrence_id": p.Occurrence, "scheduled_at": p.Slot})
	pin.ContextSHA = scheduleFingerprint(contextText)
	md, _ := json.Marshal(meta)
	pin.MetadataSHA = scheduleFingerprint(md)
	return string(contextText), meta
}

func participantSession(t *testing.T, p registeredOccurrence, access *api.AccessContext, contextText string, meta map[string]any) ([]byte, agentcontract.Assignment) {
	t.Helper()
	a, err := agentcontract.DecodeScheduleAssignment(*access.Assignment)
	if err != nil {
		t.Fatal(err)
	}
	pin := p.CoreLaunch
	binding := pin.Operator
	binding.InvocationID = p.Occurrence.String()
	binding.WorkspaceID = p.WorkspaceID.String()
	binding.AssignmentDigest = a.Confirmation.Digest
	binding.Schema = "schedule-agent-binding.v2"
	message := map[string]any{"text": a.Text, "metadata": meta, "external_key": p.DispatchKey}
	body := map[string]any{"namespace": "schedule", "external_key": a.Delivery.Thread, "allow_multiple_runs": false,
		"configuration": map[string]any{"agent": api.AgentInput{Profile: pin.Profile, Model: pin.Model}, "sandbox": map[string]any{"template": pin.Template, "services": []string{"kord"}}},
		"env":           map[string]string{"ORPHEUS_SPACE_CONTEXT": contextText}, "messages": []any{message},
		"access_context": access, "schedule_agent_binding": binding}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw, a
}

func TestScheduleParticipantsBodyProof(t *testing.T) {
	e, core, mm, p := scheduledParticipants(t, "finance")
	ctx := t.Context()
	pin := p.CoreLaunch
	space, meta := participantLaunch(p)
	contextText := []byte(space)
	access, err := e.scheduleWitness(ctx, p, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := participantSession(t, p, access, space, meta)
	if !p.coreSession(ctx, e, raw) {
		t.Fatal("valid session withheld")
	}
	replaced := bytes.ReplaceAll(raw, []byte("provider:"), []byte("other:"))
	pin.ContextSHA = scheduleFingerprint(bytes.ReplaceAll(contextText, []byte("provider:"), []byte("other:")))
	wrongOwner := strings.Replace(space, "provider:", "other:", 1)
	wrongAccess, err := e.scheduleWitness(ctx, p, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	wrongBody, _ := participantSession(t, p, wrongAccess, wrongOwner, meta)
	if p.coreSession(ctx, e, replaced) || p.coreSession(ctx, e, wrongBody) {
		t.Fatal("different account despite matching checksum")
	}
	pin.ContextSHA = scheduleFingerprint(contextText)
	for _, pair := range [][2]string{{"finance", "devkord"}, {"test", "attacker"}, {"kord", "other"}, {"occurrence_id", "occurrence_Id"}, {"allow_multiple_runs", "other_field"}, {"ORPHEUS_SPACE_CONTEXT", "NEW_ENV"}, {p.DispatchKey.String(), uuid.NewString()}, {p.Actor, strings.Repeat("x", 26)}} {
		altered := bytes.ReplaceAll(raw, []byte(pair[0]), []byte(pair[1]))
		if bytes.Equal(altered, raw) || p.coreSession(ctx, e, altered) {
			t.Fatalf("session substitution: %s", pair[0])
		}
	}
	duplicate := append([]byte(`{"namespace":"schedule",`), raw[1:]...)
	if p.coreSession(ctx, e, duplicate) {
		t.Fatal("duplicate key")
	}
	p.RootID = strings.Repeat("z", 26)
	if p.coreSession(ctx, e, raw) {
		t.Fatal("alternate thread accepted")
	}
	mm.posts[0].DeleteAt = 1
	p.RootID = mm.posts[0].ID
	if p.coreSession(ctx, e, raw) || len(core.attempts) > 0 {
		t.Fatal("deleted thread")
	}
}

// Mirror the registrar's JSON, independently of the receiver's Go types.
func participantRecord(p registeredOccurrence) []byte {
	pin, op := p.CoreLaunch, p.CoreLaunch.Operator
	record := map[string]any{
		"Schedule": p.Schedule, "Occurrence": p.Occurrence, "Slot": p.Slot, "Source": p.Source, "Agent": p.Agent,
		"Actor": p.Actor, "Principal": p.Principal, "Chat": p.Chat, "root_id": p.RootID, "audience_mode": "participants",
		"WorkspaceID": p.WorkspaceID, "DispatchKey": p.DispatchKey, "AuthorizedAt": p.AuthorizedAt, "ValidUntil": p.ValidUntil,
		"RenderedPrefix": p.RenderedPrefix, "Text": p.Text, "CoreLaunch": map[string]any{
			"profile": pin.Profile, "template": pin.Template, "model": pin.Model, "context_sha256": pin.ContextSHA, "metadata_sha256": pin.MetadataSHA,
			"operator": map[string]string{"key_id": op.KeyID, "instance_id": op.InstanceID, "generation_id": op.GenerationID,
				"deployment_id": op.DeploymentID, "operator_binding_id": op.OperatorBindingID, "policy_agent": op.PolicyAgent},
		},
	}
	raw, _ := json.Marshal(record)
	return raw
}

func TestScheduleRegistrationShape(t *testing.T) {
	_, _, _, p := scheduledParticipants(t, "mark")
	participantLaunch(p)
	raw := participantRecord(p)
	if _, err := decodeOccurrence(raw, p.Schedule, p.Occurrence); err != nil {
		t.Fatal(err)
	}
	for _, change := range [][2]string{
		{`"operator":{`, `"operator":{"schema":"schedule-agent-binding.v2",`},
		{`"profile":`, `"profile":"other","profile":`}, {`"model":null,`, ""},
		{`"instance_id":`, `"Instance_id":`}, {p.CoreLaunch.Operator.GenerationID, p.CoreLaunch.Operator.InstanceID},
		{`"Text":`, `"ReadersDigest":"other","Text":`}, {"participants", ""}, {"root_id", "thread"},
	} {
		altered := bytes.Replace(raw, []byte(change[0]), []byte(change[1]), 1)
		if _, err := decodeOccurrence(altered, p.Schedule, p.Occurrence); err == nil {
			t.Errorf("accepted changed registration: %s", change[0])
		}
	}
	legacy, _ := json.Marshal(map[string]any{
		"Schedule": p.Schedule, "Occurrence": p.Occurrence, "Slot": p.Slot.Truncate(5 * time.Minute), "Source": p.Source,
		"Agent": p.Agent, "Actor": p.Actor, "Principal": p.Principal, "Chat": p.Chat, "Text": p.Text,
		"ReadersDigest": scheduleFingerprint([]byte("[42]")), "Revision": "old",
	})
	previous, err := decodeOccurrence(legacy, p.Schedule, p.Occurrence)
	if err != nil || previous.participants() || previous.Revision != "old" || previous.Chat != p.Chat {
		t.Fatal("legacy registration changed")
	}
}

func TestScheduleDirectDirectoryWithoutStaticAccounts(t *testing.T) {
	e, core, mm, p := scheduledParticipants(t, "mark")
	participantLaunch(p)
	w := &e.Config.Workflows[0]
	w.IncludeIDs = nil
	w.Access.IdentityProjection.Subjects = nil
	w.DirectMessages, mm.channel.Type = true, "D"
	t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
	var account atomic.Int64
	account.Store(42)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			ID     string `json:"request_id"`
			Params struct {
				Accounts map[string]int64
				IDs      []string `json:"external_ids"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch req.Method {
		case "external.resolve_audience_accounts":
			if len(req.Params.IDs) != 1 || req.Params.IDs[0] != p.Actor {
				t.Error("unexpected directory subject")
				return
			}
			result = map[string]int64{p.Actor: account.Load()}
		case "external.confirm_audience":
			result = account.Load() > 0 && len(req.Params.Accounts) == 1 && req.Params.Accounts[p.Actor] == account.Load()
		default:
			t.Error("unexpected directory method", req.Method)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "request_id": req.ID, "result": result})
	}))
	defer srv.Close()
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", srv.URL)
	accountDirectoryHTTP = srv.Client()
	got, err := e.scheduleWitness(t.Context(), p, time.Now())
	if err != nil || string(got.ScopeContext["actor_user_id"]) != "42" || string(got.ScopeContext["reader_user_ids"]) != "[42]" {
		t.Fatal("personal participant was not resolved", err)
	}
	for _, replacement := range []int64{77, 0} {
		account.Store(replacement)
		if _, err := e.scheduleWitness(t.Context(), p, time.Now()); err == nil {
			t.Fatal("registered owner replaced or missing")
		}
	}
	if len(w.Access.IdentityProjection.Subjects) != 0 || len(core.attempts) != 0 || mm.calls != 0 {
		t.Fatal("directory read changed configuration or dispatched work")
	}
}

func scheduleTestFiles(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("requires root-owned registration and key files in an isolated test container")
	}
	oldRegistry, oldKeys := scheduleRegistryDir, addressDirectory
	t.Cleanup(func() { scheduleRegistryDir, addressDirectory = oldRegistry, oldKeys })
	scheduleRegistryDir, addressDirectory = t.TempDir(), t.TempDir()
}

func putScheduleFile(t *testing.T, dir, name string, body []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestScheduleDirectHTTPRestartAndExactCoreConfirmation(t *testing.T) {
	scheduleTestFiles(t)
	e, core, mm, p := scheduledParticipants(t, "finance")
	e.Config.Workflows[0].DirectMessages, mm.channel.Type = true, "D"
	p.Text = strings.Repeat("<", 1<<20) // The escaped request exceeds the ordinary audience body budget.
	p.CoreLaunch.Model = new("model")
	space, meta := participantLaunch(p)
	caller := strings.Repeat("c", 32)
	putScheduleFile(t, scheduleRegistryDir, "caller.key", []byte(caller+"\n"))
	name := p.Schedule.String() + ".json"
	putScheduleFile(t, scheduleRegistryDir, name, participantRecord(p))
	scope := agentcontract.OccurrenceWitnessConfig{Source: p.Source, WorkspaceID: p.WorkspaceID.String(), KeyID: "test", Key: [32]byte{7}}
	keyFile := putScheduleFile(t, addressDirectory, p.Source+"."+scope.WorkspaceID+".test.witness.key", scope.Key[:])
	path := "/internal/schedules/" + p.Schedule.String() + "/occurrences/" + p.Occurrence.String()
	post := func(h http.Handler, suffix string, body []byte, code int) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path+suffix, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+caller)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != code || rec.Header().Get("Cache-Control") != "no-store" || code == 403 && rec.Body.String() != "schedule unconfirmed\n" {
			t.Fatalf("unexpected schedule response %q: %d, want %d", suffix, rec.Code, code)
		}
		return rec.Body.Bytes()
	}
	first := (&Runtime{Engine: e}).Handler()
	var access api.AccessContext
	if err := json.Unmarshal(post(first, "", nil, 200), &access); err != nil || access.Assignment == nil {
		t.Fatal("missing approved assignment", err)
	}
	body, task := participantSession(t, p, &access, space, meta)
	// Recreate the listener without any in-memory registration or prior response.
	manager := &Manager{connections: map[config.Endpoint]connection{e.Config.Workflows[0].Mattermost: {runtime: &Runtime{Engine: e}}}}
	h := manager.Handler()
	const finalize = "/assignment-request"
	proof := map[string]string{}
	digest := sha256.Sum256(body)
	if json.Unmarshal(post(h, finalize, body, 200), &proof) != nil || len(proof) != 3 || proof["body_sha256"] != hex.EncodeToString(digest[:]) ||
		proof["dispatch_key"] != p.DispatchKey.String() || !agentcontract.VerifyAssignmentRequest(strings.Repeat("a", 32), "/api/v1/sessions", p.DispatchKey, digest, proof["signature"]) {
		t.Fatal("Core did not verify the exact request")
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	confirm := func(want bool) {
		t.Helper()
		_, err := agentcontract.ConfirmOccurrence(t.Context(), srv.Client(), srv.URL+"/internal/audience/confirm", strings.Repeat("a", 32), task, scope)
		if (err == nil) != want {
			t.Fatalf("Core confirmation: %v, want success %t", err, want)
		}
	}
	confirm(true)
	if err := os.Chmod(keyFile, 0644); err != nil {
		t.Fatal(err)
	}
	confirm(false)
	if err := os.Chmod(keyFile, 0600); err != nil {
		t.Fatal(err)
	}
	changed := p
	changed.DispatchKey = uuid.New()
	putScheduleFile(t, scheduleRegistryDir, name, participantRecord(changed))
	post(h, finalize, bytes.ReplaceAll(body, []byte(p.DispatchKey.String()), []byte(changed.DispatchKey.String())), 403)
	confirm(false)
	putScheduleFile(t, scheduleRegistryDir, name, participantRecord(p))
	mm.audience = append(mm.audience, strings.Repeat("n", 26))
	confirm(false)
	mm.audience = mm.audience[:2]
	putScheduleFile(t, scheduleRegistryDir, "caller.key", []byte(strings.Repeat("b", 32)))
	post(h, "", nil, 403)
	post(h, finalize, body, 403)
	if err := os.Remove(filepath.Join(scheduleRegistryDir, name)); err != nil {
		t.Fatal(err)
	}
	confirm(false)
	if len(core.attempts) != 0 || mm.calls != 0 {
		t.Fatal("confirmation created a task or published a post")
	}
}
