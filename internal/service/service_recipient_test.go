package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus/agentcontract"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
)

func TestVerifiedServiceRecipient(t *testing.T) {
	e, _, mm, _, key, _ := protectedFixture(t)
	human, peer := mm.posts[0].UserID, strings.Repeat("x", 26)
	dir := t.TempDir()
	const doc = `---
id: assistant
revision: "1"
reconcile_from: "2026-09-23T00:00:00Z"
admit_from: "2026-09-23T00:00:01.001Z"
profile: default
sandbox_template: test
agent_id: counsel
participant_routing: true
direct_messages: true
group_messages: true
private_channels: true
start_on_mention: true
link_expansion:
  enabled: false
services: [kord]
participant_tools: [agent-memory]
mattermost:
  base_url: https://chat.example.com
  token_env: MATTERMOST_BOT_TOKEN
access_context:
  namespace: mattermost:assistant
  bot_id: BOT
  service_recipient: SERVICE
  verify_account_cards: true
  local_files: true
  connector_input: true
  scope_context:
    agent_id: counsel
    policy_space_id: participants
  identity_projection:
    actor_field: actor_user_id
    audience_field: reader_user_ids
---
Assistant.
`
	raw := strings.NewReplacer("bot_id: BOT", "bot_id: "+mm.bot, "service_recipient: SERVICE", "service_recipient: "+peer).Replace(doc)
	if err := os.WriteFile(filepath.Join(dir, "assistant.md"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKFLOWS_DIR", dir)
	t.Setenv("ORPHEUS_BASE_URL", "http://orpheus:8080")
	t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	w, err := cfg.Workflows[0].ForChat(key.Channel)
	if err != nil {
		t.Fatal(err)
	}
	mm.channel = mattermost.Channel{}
	if err := json.Unmarshal([]byte(`{"type":"P","shared":null,"delete_at":0,"id":"`+key.Channel+`"}`), &mm.channel); err != nil {
		t.Fatal(err)
	}
	mm.audience = append(mm.audience, peer)
	mm.users = map[string]mattermost.User{peer: {ID: peer, IsBot: true}}
	former := strings.Repeat("q", 26)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		var in struct {
			ID     string `json:"request_id"`
			Method string `json:"method"`
			Params struct {
				IDs    []string       `json:"external_ids"`
				People map[string]int `json:"accounts"`
				Bots   map[string]any `json:"tool_recipients"`
			} `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			t.Error("request")
			return
		}
		var result any = true
		if in.Method == "external.resolve_audience_accounts" {
			accounts := map[string]int{human: 42}
			if slices.Contains(in.Params.IDs, former) {
				accounts[former] = 83
			}
			if slices.Contains(in.Params.IDs, strings.Repeat("z", 26)) {
				accounts[strings.Repeat("z", 26)] = 84
			}
			if !slices.Contains(in.Params.IDs, human) || len(in.Params.IDs) != len(accounts) {
				t.Error("incorrect people")
			}
			result = accounts
		} else {
			count := 1
			if in.Params.People[former] == 83 {
				count++
			}
			if len(in.Params.People) != count || in.Params.People[human] != 42 || len(in.Params.Bots) != 0 {
				t.Error("recipient became a principal")
			}
			if in.Params.Bots != nil {
				result = map[string]any{"services": []string{"agent-memory"}}
			}
		}
		_ = json.NewEncoder(out).Encode(map[string]any{"request_id": in.ID, "ok": true, "result": result})
	}))
	prev := accountDirectoryHTTP
	accountDirectoryHTTP = srv.Client()
	t.Cleanup(func() { accountDirectoryHTTP = prev; srv.Close() })
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", srv.URL)
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_TOKEN", strings.Repeat("d", 32))
	roster, _, err := e.confirmAudience(t.Context(), w, key)
	if err != nil {
		t.Fatal(err)
	}
	readers, err := corporateReaders(w, roster)
	if err != nil || len(readers) != 1 || readers[0].ID != human {
		t.Fatal(readers, err)
	}
	scope, allowed, err := projectAccess(*w.Access, roster, human)
	if err != nil || len(allowed) != 2 || string(scope["reader_user_ids"]) != "[42]" {
		t.Fatal(scope, allowed, err)
	}
	if _, _, err := projectAccess(*w.Access, roster, peer); err == nil {
		t.Fatal("bot authored input")
	}
	legacy := w
	legacy.ParticipantTools = []string{"unrelated-legacy-service"}
	tools, err := participantTools(t.Context(), legacy, roster)
	if err != nil || !slices.Equal(tools, []string{"agent-memory"}) {
		t.Fatal(tools, err)
	}
	for _, status := range []int{200, 403, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/services" {
					t.Error("unexpected Core request")
					out.WriteHeader(404)
					return
				}
				out.WriteHeader(status)
				if status == http.StatusOK {
					_ = json.NewEncoder(out).Encode(map[string]any{"items": []map[string]any{{"code": "unrelated-service"}}})
				} else {
					_ = json.NewEncoder(out).Encode(map[string]any{"error": map[string]string{"code": "service_access_denied", "message": traceSecret}})
				}
			}))
			defer srv.Close()
			c, err := orpheus.New(config.Config{Orpheus: config.Endpoint{BaseURL: srv.URL}}, "synthetic")
			if err != nil {
				t.Fatal(err)
			}
			check := &Engine{API: c, Bot: e.Bot}
			log := captureTrace(t, check)
			ctx := check.trace(key, traceReply).bind(t.Context())
			chosen, err := check.installedTools(ctx, legacy, roster)
			log.one(t, traceReply, "provider", "seen", "tools_resolved")
			if len(chosen) > 0 || strings.Contains(log.String(), "denied") {
				t.Fatal("catalog became an authority")
			}
			if status == http.StatusOK {
				if err != nil {
					t.Fatal(err)
				}
				log.one(t, traceReply, "route", "skipped", "tool_not_installed")
				return
			}
			if _, denied := errors.AsType[*audienceDenial](err); err == nil || denied || orpheus.Code(err) != "" || strings.Contains(err.Error(), traceSecret) {
				t.Fatal("catalog response confused with participant denial")
			}
			log.one(t, traceReply, "route", "failed", "service_catalog_unavailable")
		})
	}
	noPeer := []string{mm.bot, human}
	if audienceRevision(w, roster) == audienceRevision(w, noPeer) {
		t.Fatal("service bot missing from confirmation")
	}
	if _, _, err = projectAccess(*w.Access, noPeer, human); err != nil {
		t.Fatal(err)
	}
	key.Source, key.Workflow = w.Mattermost.Source(e.Bot.ID), w.ID
	e.SourceID = key.Source
	e.Config = cfg
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("a", 32))
	env := conversation.Envelope{Source: key.Source, Workflow: w.ID, Channel: key.Channel, Root: key.Root, Anchor: mm.posts[0].ID, TriggerIDs: []string{mm.posts[0].ID}}
	env.Revision, env.Request.BotID = w.EffectiveRevision, e.Bot.ID
	access, proof, err := e.admission(t.Context(), w, key, env, mm.posts)
	if err != nil {
		t.Fatal(err)
	}
	env.AccessContext, env.AccessProof = access, proof
	p := pending{Workflow: w, Envelope: env}
	if err = corporateAssignment(&p); err != nil {
		t.Fatal(err)
	}
	task, err := agentcontract.Decode(*access.Assignment)
	if err != nil {
		t.Fatal(err)
	}
	if !task.ContinuousRun {
		t.Fatal("missing signed continuity")
	}
	if err = e.confirmCorporate(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	// Group DMs use the same signed assignment and include every observed human.
	g, err := cfg.Route(key.Channel, "G")
	if err != nil || g == nil || !g.ParticipantRouting || g.OrdinaryUse() {
		t.Fatal("group route", err)
	}
	mm.channel.Type = "G"
	groupEnv := env
	groupEnv.AccessContext, groupEnv.AccessProof, err = e.admission(t.Context(), *g, key, groupEnv, mm.posts)
	if err != nil {
		t.Fatal(err)
	}
	groupPending := pending{Workflow: *g, Envelope: groupEnv}
	if err = corporateAssignment(&groupPending); err != nil {
		t.Fatal(err)
	}
	groupTask, err := agentcontract.Decode(*groupEnv.AccessContext.Assignment)
	if err != nil || !groupTask.ContinuousRun || groupTask.Audience.ChannelType != "G" || groupTask.Audience.Kind != "exact" || len(groupTask.Readers) != 1 {
		t.Fatal("group witness", err)
	}
	if err = e.confirmCorporate(t.Context(), groupTask); err != nil {
		t.Fatal(err)
	}
	mm.fail = true
	if err = e.participantOutput(t.Context(), *g, key, groupEnv); err != nil {
		t.Fatal("group delivery", err)
	}
	if _, _, err = e.admission(t.Context(), *g, key, groupEnv, mm.posts); err == nil {
		t.Fatal("new run without current members")
	}
	mm.fail = false
	mm.channel.Type = "P"
	output := func() error { return e.participantOutput(t.Context(), w, key, env) }
	if err = output(); err != nil {
		t.Fatal(err)
	}
	// Create an assignment with two actual directory identities, then
	// remove one before the simulated Mattermost publish.
	before := slices.Clone(roster)
	mm.audience = append(slices.Clone(roster), former)
	slices.Sort(mm.audience)
	current := env
	current.Schema = 1
	current.Kind = "initial"
	current.Render = conversation.Render{Version: 1, MaxChars: 4000}
	current.AccessContext, current.AccessProof, err = e.admission(t.Context(), w, key, current, mm.posts)
	if err != nil {
		t.Fatal(err)
	}
	original := pending{Workflow: w, Envelope: current}
	if err = corporateAssignment(&original); err != nil {
		t.Fatal(err)
	}
	mm.audience = before
	reads := mm.reads
	mm.fail = true
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", "")
	if err = e.participantOutput(t.Context(), w, key, current); err != nil {
		t.Fatal("remaining reader and service recipient", err)
	}
	r := conversation.Run{ID: "prior", Status: "completed", SessionID: "previous", FinalMessageID: "answer"}
	session := conversation.Session{ID: r.SessionID, Messages: []conversation.Message{
		{ID: "input", RunID: r.ID, Role: "user", Metadata: testMetadata(current)},
		{ID: "answer", RunID: r.ID, Role: "assistant", Kind: "answer", Text: "test output", Position: 1},
	}}
	pub := &delivery.Publisher{MM: mm, Key: key, BotID: e.Bot.ID, Posts: mm.posts}
	// Even when a receipt has disappeared, a signed assignment issued to a
	// pre-journal receiver must never generate a fresh post after cutover.
	historical, err := conversation.Decode(testMetadata(current))
	if err != nil {
		t.Fatal(err)
	}
	old, err := agentcontract.Decode(*historical.AccessContext.Assignment)
	if err != nil {
		t.Fatal(err)
	}
	old.ContinuousRun = false
	if err = old.Seal(os.Getenv("ORPHEUS_AUDIENCE_SECRET")); err != nil {
		t.Fatal(err)
	}
	oldRaw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	*historical.AccessContext.Assignment = oldRaw
	if e.participantOutput(t.Context(), w, key, historical) == nil {
		t.Fatal("pre-journal binding accepted")
	}
	oldSession := session
	oldSession.Messages = slices.Clone(session.Messages)
	oldSession.Messages[0].Metadata = testMetadata(historical)
	for range 2 {
		if err = e.publish(t.Context(), pub, oldSession, r, w); err != nil || mm.calls != 0 {
			t.Fatal("historical answer replay", err, mm.calls)
		}
	}
	busy := r
	busy.Status = "running"
	if err = e.publish(t.Context(), pub, oldSession, busy, w); err == nil || mm.calls != 0 {
		t.Fatal("missing drain guard", err, mm.calls)
	}
	if err = e.publish(t.Context(), pub, session, r, w); !errors.Is(err, errReviewPending) || mm.calls != 0 || mm.reads <= reads {
		t.Fatal("unconfirmed private audience", err, mm.calls)
	}
	reads = mm.reads
	mm.audience = append(slices.Clone(before), strings.Repeat("z", 26))
	if err = e.participantOutput(t.Context(), w, key, current); err != nil || mm.reads != reads {
		t.Fatal("new members must not reopen an admitted run", err)
	}
	for _, change := range []string{"channel", "source", "thread", "assignment", "service", "scope", "bot", "revision"} {
		bad, err := conversation.Decode(testMetadata(current))
		if err != nil {
			t.Fatal(err)
		}
		switch change {
		case "channel":
			bad.Channel = former
		case "source":
			bad.Source = "other"
		case "thread":
			bad.Root = former
		case "assignment":
			bad.AccessContext.Assignment = nil
		case "service":
			bad.AccessProof.AudienceSubjects = slices.DeleteFunc(bad.AccessProof.AudienceSubjects, func(id string) bool { return id == peer })
		case "scope":
			bad.AccessContext.ScopeContext["actor_user_id"] = json.RawMessage("99")
		case "bot":
			bad.Request.BotID = peer
		case "revision":
			bad.Revision += "-changed"
		}
		if err = e.participantOutput(t.Context(), w, key, bad); err == nil {
			t.Fatal("accepted changed " + change)
		}
	}
	mm.fail = false
	mm.audience = roster
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", srv.URL)
	for _, shared := range []mattermost.ChannelSharing{"", mattermost.SharedChannel} {
		mm.channel.Shared = shared
		if e.confirmCorporate(t.Context(), task) == nil || output() == nil {
			t.Fatal("unconfirmed or shared channel retained access")
		}
	}
	mm.channel.Shared = mattermost.LocalChannel
	mm.audience = noPeer
	if e.confirmCorporate(t.Context(), task) == nil || output() != nil {
		t.Fatal("a new admission must recheck the bot while the accepted run keeps its scope")
	}
	mm.audience = roster
	mm.channel.Type = "O"
	if output() == nil {
		t.Fatal("output accepted after conversion to public")
	}
	mm.channel.Type = "P"
	group := w
	group.ParticipantRouting = false
	group.Access = &config.Access{OrdinaryAgentUse: true, ChannelOnly: true, Namespace: w.Access.Namespace, BotID: mm.bot}
	recipients := []ordinaryRecipient{{ID: mm.bot, Kind: "bot"}, {ID: peer, Kind: "bot"}, {ID: human, Kind: "human"}}
	if err = e.confirmGroupCards(t.Context(), group, recipients, roster); err != nil {
		t.Fatal(err)
	}
	e.Config = config.Config{}
	e.setCorporateConfig(cfg)
	recipients[1].Kind = "human"
	if e.confirmGroupCards(t.Context(), group, recipients, roster) == nil {
		t.Fatal("unverified peer in group DM")
	}
	removed := w
	accessWithoutPeer := *w.Access
	accessWithoutPeer.ServiceRecipient = ""
	removed.Access = &accessWithoutPeer
	cfg.Workflows = []config.Workflow{removed}
	e.setCorporateConfig(cfg)
	recipients[1].Kind = "bot"
	if e.confirmGroupCards(t.Context(), group, recipients, roster) == nil {
		t.Fatal("group accepted bot removed by configuration reload")
	}
	mm.users[peer] = mattermost.User{ID: peer}
	if _, _, err = e.confirmAudience(t.Context(), w, key); err == nil {
		t.Fatal("human treated as a service bot")
	}
}
