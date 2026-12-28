package service

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

// Use the validated participant workflow rather than preloading employee cards.
type currentDirectory struct {
	cards   map[string]int
	blocked string
	checked map[string]int
}

func currentReaders(t *testing.T, agent, peer string) (*Engine, *accessAPI, *accessSource, registeredOccurrence, *currentDirectory) {
	t.Helper()
	e, core, mm, p := scheduledParticipants(t, agent)
	dir := t.TempDir()
	raw := fmt.Sprintf(`---
id: %[1]s-mattermost-participants
agent_id: %[1]s
revision: "1"
reconcile_from: "2020-01-01T00:00:00Z"
profile: default
sandbox_template: test
services: [kord]
participant_routing: true
private_channels: true
start_on_mention: true
link_expansion: {enabled: false}
mattermost: {base_url: "https://chat.invalid", token_env: TEST_TOKEN}
access_context:
  namespace: mattermost:%[1]s
  bot_id: "%[2]s"
  verify_account_cards: true
  scope_context: {agent_id: %[1]s, policy_space_id: participants}
  identity_projection: {actor_field: actor_user_id, audience_field: reader_user_ids}
---
Test.
`, agent, e.Bot.ID)
	if peer != "" {
		raw = strings.Replace(raw, "  verify_account_cards: true", "  verify_account_cards: true\n  local_files: true\n  connector_input: true\n  service_recipient: "+peer, 1)
		mm.users = map[string]mattermost.User{peer: {ID: peer, IsBot: true}}
	}
	if err := os.WriteFile(filepath.Join(dir, "participants.md"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKFLOWS_DIR", dir)
	t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	e.Config = cfg
	p.Source = cfg.Workflows[0].Mattermost.Source(e.Bot.ID)
	e.SourceID = p.Source
	d := &currentDirectory{cards: map[string]int{p.Actor: 42, strings.Repeat("n", 26): 77, strings.Repeat("z", 26): 88}}
	accountDirectoryHTTP = &http.Client{Transport: localRoundTrip(func(r *http.Request) (*http.Response, error) {
		var req struct {
			ID     string `json:"request_id"`
			Method string
			Params struct {
				Provider string
				Agent    string   `json:"agent_key"`
				IDs      []string `json:"external_ids"`
				Accounts map[string]int
				Tools    map[string]any `json:"tool_recipients"`
			}
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Params.Agent != agent || req.Params.Provider != "mattermost" {
			t.Fatal("wrong directory request")
		}
		var result any
		switch req.Method {
		case "external.resolve_audience_accounts":
			found := map[string]int{}
			for _, id := range req.Params.IDs {
				if uid, ok := d.cards[id]; ok {
					found[id] = uid
				}
			}
			result = found
		case "external.confirm_audience":
			d.checked = req.Params.Accounts
			ok := len(d.checked) > 0
			for id, uid := range d.checked {
				ok = ok && id != d.blocked && d.cards[id] == uid && uid > 0
			}
			result = ok
			if ok && req.Params.Tools != nil {
				result = map[string]any{"services": []string{}}
			}
		default:
			t.Fatal("unexpected method")
		}
		rec := httptest.NewRecorder()
		if err := json.NewEncoder(rec).Encode(map[string]any{"request_id": req.ID, "ok": true, "result": result}); err != nil {
			t.Fatal(err)
		}
		return rec.Result(), nil
	})}
	return e, core, mm, p, d
}

func (d *currentDirectory) verify(t *testing.T, access *api.AccessContext, readers []string) agentcontract.Assignment {
	t.Helper()
	if access == nil || access.Assignment == nil {
		t.Fatal("missing assignment")
	}
	a, err := agentcontract.Decode(*access.Assignment)
	if err != nil || a.Verify(strings.Repeat("a", 32), time.Now()) != nil || !a.Audience.Complete || len(a.Readers) != len(readers) {
		t.Fatal("invalid current assignment", err)
	}
	want := map[string]int{}
	for _, id := range readers {
		want[id] = d.cards[id]
	}
	if !maps.Equal(want, d.checked) {
		t.Fatal("not every current account was checked")
	}
	var ids []int
	if json.Unmarshal(access.ScopeContext["reader_user_ids"], &ids) != nil || len(ids) != len(want) {
		t.Fatal("wrong service audience")
	}
	for _, reader := range a.Readers {
		if want[reader.ID] == 0 || strconv.Itoa(want[reader.ID]) != reader.PrincipalID || !slices.Contains(ids, want[reader.ID]) {
			t.Fatal("different account signed")
		}
		delete(want, reader.ID)
	}
	if len(want) != 0 {
		t.Fatal("missing reader")
	}
	return a
}

func serviceRecord(t *testing.T, p registeredOccurrence, slot time.Time, revision, readers string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"Schedule": p.Schedule, "Occurrence": p.Occurrence, "Slot": slot, "Source": p.Source,
		"Agent": p.Agent, "Actor": p.Actor, "Principal": p.Principal, "Chat": p.Chat, "Text": p.Text,
		"ReadersDigest": scheduleFingerprint([]byte(readers)), "Revision": revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCurrentScheduleReaders(t *testing.T) {
	for _, agent := range []string{"mark", "devkord", "finance", "cxassist", "counsel"} {
		for _, mode := range []string{"service", "participants"} {
			t.Run(agent+"/"+mode, func(t *testing.T) {
				e, core, mm, p, d := currentReaders(t, agent, "")
				modern := p
				w := e.Config.Workflows[0]
				owner, second, third := p.Actor, strings.Repeat("n", 26), strings.Repeat("z", 26)
				now := time.Now().UTC()
				if mode == "service" {
					slot := now.Truncate(5 * time.Minute)
					now = slot.Add(time.Minute)
					record := serviceRecord(t, p, slot, w.EffectiveRevision, "[42,77]")
					var err error
					p, err = decodeOccurrence(record, p.Schedule, p.Occurrence)
					if err != nil {
						t.Fatal(err)
					}
				}
				var prior agentcontract.Assignment
				launch := func(readers []string, allowed bool) {
					t.Helper()
					mm.audience = append([]string{e.Bot.ID}, readers...)
					p.Occurrence = uuid.New()
					if p.participants() {
						participantLaunch(p)
					}
					d.checked = nil
					got, err := e.scheduleWitness(t.Context(), p, now)
					if !allowed {
						if err == nil || got != nil {
							t.Fatal("unconfirmed reader was admitted")
						}
						return
					}
					if err != nil {
						t.Fatalf("new occurrence with %d confirmed readers: %v", len(readers), err)
					}
					task := d.verify(t, got, readers)
					if !p.matches(task, now) || p.matches(prior, now) || task.Delivery.Chat != p.Chat || task.Author.ID != owner || task.Agent != agent {
						t.Fatal("wrong occurrence or route")
					}
					prior = task
				}
				launch([]string{owner, second}, true)
				launch([]string{owner, second, third}, true)
				d.blocked = second
				launch([]string{owner, second, third}, false)
				launch([]string{owner, third}, true)
				launch([]string{owner, second}, false)
				d.blocked = ""
				launch([]string{owner, second}, true)
				launch([]string{owner, third}, true)
				launch([]string{owner}, true)
				launch([]string{third}, false)
				launch([]string{owner, strings.Repeat("x", 26)}, false)
				mm.fail = true
				launch([]string{owner, second}, false)
				mm.fail = false
				if mode == "service" {
					// The same schedule now has a participant registration with a real root.
					modern.Occurrence = uuid.New()
					space, meta := participantLaunch(modern)
					current, err := decodeOccurrence(participantRecord(modern), modern.Schedule, modern.Occurrence)
					if err != nil || current.matches(prior, time.Now()) {
						t.Fatal("wrong registration after upgrade", err)
					}
					mm.audience = []string{e.Bot.ID, owner, third}
					got, err := e.scheduleWitness(t.Context(), current, time.Now())
					if err != nil {
						t.Fatal(err)
					}
					d.verify(t, got, []string{owner, third})
					raw, _ := participantSession(t, current, got, space, meta)
					if !current.coreSession(t.Context(), e, raw) {
						t.Fatal("upgraded registration rejected")
					}
					mm.audience = []string{e.Bot.ID, owner, second}
					if current.coreSession(t.Context(), e, raw) {
						t.Fatal("prior signature reused after replacement")
					}
				}
				if len(w.Access.IdentityProjection.Subjects) != 0 || len(core.attempts) != 0 || mm.calls != 0 {
					t.Fatal("witness changed route or dispatched work")
				}
			})
		}
	}
}

func TestCurrentThreadReaders(t *testing.T) {
	for _, agent := range []string{"mark", "devkord", "finance", "cxassist", "counsel"} {
		t.Run(agent, func(t *testing.T) {
			e, core, mm, p, d := currentReaders(t, agent, "")
			owner, second, third := p.Actor, strings.Repeat("n", 26), strings.Repeat("z", 26)
			selected, err := e.Config.Route(p.Chat, mm.channel.Type)
			if err != nil || selected == nil || selected.AgentID != agent || !slices.Equal(selected.IncludeIDs, []string{p.Chat}) {
				t.Fatal("incorrect participant route", err)
			}
			key := conversation.Key{Source: e.SourceID, Workflow: selected.ID, Channel: p.Chat, Root: p.RootID}
			var prev agentcontract.Assignment
			for i, readers := range [][]string{{owner, second}, {owner, second, third}, {owner, third}, {owner, second}, {owner}} {
				if i > 0 {
					completeAccessRun(core)
					appendAccessPost(mm, key, fmt.Sprintf("%026d", i+10), owner, "@orpheus next", mm.posts[0].CreateAt+int64(i))
				}
				mm.audience = append([]string{e.Bot.ID}, readers...)
				if i > 0 && e.confirmCorporate(t.Context(), prev) == nil {
					t.Fatal("prior assignment reconfirmed for a different roster")
				}
				d.checked = nil
				if err := e.Thread(t.Context(), *selected, key, mm.channel, true); err != nil || len(core.attempts) != i+1 {
					t.Fatalf("step %d admissions %d: %v", i, len(core.attempts), err)
				}
				attempt := core.attempts[i]
				task := d.verify(t, attempt.Envelope.AccessContext, readers)
				if task.Agent != agent || task.InvocationID == prev.InvocationID || task.Delivery.Chat != p.Chat || task.Delivery.Thread != p.RootID || task.Delivery.Source != p.Source || attempt.Run != "" || attempt.Session != "" {
					t.Fatal("reused session or misdirected assignment")
				}
				s := &core.snapshot.Sessions[len(core.snapshot.Sessions)-1]
				s.ExternalKey = key.External()
				s.Services = slices.Clone(attempt.Workflow.Services)
				prev = task
			}
			completeAccessRun(core)
			appendAccessPost(mm, key, strings.Repeat("y", 26), owner, "@orpheus later", mm.posts[0].CreateAt+6)
			mm.audience = []string{e.Bot.ID, owner, third}
			d.blocked = third
			before := len(core.attempts)
			if err := e.Thread(t.Context(), *selected, key, mm.channel, true); err == nil || len(core.attempts) != before {
				t.Fatal("denied reader submitted")
			}
			d.blocked = ""
			if err := e.Thread(t.Context(), *selected, key, mm.channel, true); err != nil || len(core.attempts) != before+1 {
				t.Fatal("fresh confirmation failed", err)
			}
			d.verify(t, core.attempts[before].Envelope.AccessContext, []string{owner, third})
		})
	}
}

func TestServiceScheduleRecipient(t *testing.T) {
	e, _, mm, p, d := currentReaders(t, "counsel", strings.Repeat("j", 26))
	w := e.Config.Workflows[0]
	peer := w.Access.ServiceRecipient
	now := time.Now().UTC().Truncate(5 * time.Minute)
	record := serviceRecord(t, p, now, w.EffectiveRevision, "[42]")
	p, err := decodeOccurrence(record, p.Schedule, p.Occurrence)
	if err != nil {
		t.Fatal(err)
	}
	mm.audience = []string{e.Bot.ID, p.Actor, peer}
	got, err := e.scheduleWitness(t.Context(), p, now)
	if err != nil {
		t.Fatal(err)
	}
	signed := d.verify(t, got, []string{p.Actor})
	if err = e.confirmCorporate(t.Context(), signed); err != nil {
		t.Fatal("live confirmation failed", err)
	}
	if !p.matches(signed, now) {
		t.Fatal("configured service recipient rejected by registration")
	}
	t.Run("registry", func(t *testing.T) {
		scheduleTestFiles(t)
		putScheduleFile(t, scheduleRegistryDir, p.Schedule.String()+".json", record)
		if !currentSchedule(signed, e.SourceID, now) {
			t.Fatal("registered service assignment rejected")
		}
		for _, change := range []func(*agentcontract.Assignment){
			func(a *agentcontract.Assignment) { a.Delivery.Chat = strings.Repeat("x", 26) },
			func(a *agentcontract.Assignment) { a.Agent = "finance" },
			func(a *agentcontract.Assignment) { a.Delivery.Source = "other" },
		} {
			other := signed
			change(&other)
			if currentSchedule(other, e.SourceID, now) {
				t.Fatal("different destination or agent accepted")
			}
		}
	})
	other := signed
	other.Confirmation.Revision = w.EffectiveRevision + ":service:" + strings.Repeat("k", 26)
	if e.confirmCorporate(t.Context(), other) == nil {
		t.Fatal("different service recipient accepted")
	}
	other.Confirmation.Revision = "other:service:" + peer
	if p.matches(other, now) {
		t.Fatal("different workflow accepted")
	}
	mm.audience = []string{e.Bot.ID, p.Actor}
	if e.confirmCorporate(t.Context(), signed) == nil {
		t.Fatal("assignment confirmed after service recipient left")
	}
	p.Occurrence = uuid.New()
	got, err = e.scheduleWitness(t.Context(), p, now)
	if err != nil || !p.matches(d.verify(t, got, []string{p.Actor}), now) {
		t.Fatal("new occurrence without service recipient denied", err)
	}
}
