package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus/agentcontract"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

func TestVerifiedServiceRecipient(t *testing.T) {
	e, _, mm, _, key, _ := protectedFixture(t)
	human, peer := mm.posts[0].UserID, strings.Repeat("x", 26)
	dir := t.TempDir()
	const doc = `---
id: assistant
revision: "1"
reconcile_from: "2026-09-23T00:00:00Z"
profile: default
sandbox_template: test
agent_id: assistant
participant_routing: true
direct_messages: true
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
    agent_id: assistant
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
	tools, err := participantTools(t.Context(), w, roster)
	if err != nil || !slices.Equal(tools, []string{"agent-memory"}) {
		t.Fatal(tools, err)
	}
	noPeer := []string{mm.bot, human}
	if audienceRevision(w, roster) == audienceRevision(w, noPeer) {
		t.Fatal("service bot missing from confirmation")
	}
	if _, _, err = projectAccess(*w.Access, noPeer, human); err != nil {
		t.Fatal(err)
	}
	e.SourceID = key.Source
	e.Config = cfg
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("a", 32))
	env := conversation.Envelope{Source: key.Source, Workflow: w.ID, Channel: key.Channel, Root: key.Root, Anchor: mm.posts[0].ID, TriggerIDs: []string{mm.posts[0].ID}}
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
	if err = e.confirmCorporate(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	output := func(ids []string) error { return e.confirmBotOutput(t.Context(), env, key, ids, time.Now(), true) }
	if err = output(roster); err != nil {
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
	if err = e.confirmBotOutput(t.Context(), current, key, before, time.Now(), true); err != nil {
		t.Fatal("remaining reader and service recipient", err)
	}
	if err = e.confirmBotOutput(t.Context(), current, key, append(slices.Clone(before), strings.Repeat("z", 26)), time.Now(), true); err == nil {
		t.Fatal("new reader accepted")
	}
	r := conversation.Run{ID: "prior", Status: "completed", SessionID: "previous", FinalMessageID: "answer"}
	session := conversation.Session{ID: r.SessionID, Messages: []conversation.Message{
		{ID: "input", RunID: r.ID, Role: "user", Metadata: testMetadata(current)},
		{ID: "answer", RunID: r.ID, Role: "assistant", Kind: "answer", Text: "test output", Position: 1},
	}}
	pub := &delivery.Publisher{MM: mm, Key: key, BotID: e.Bot.ID, Posts: mm.posts}
	if err = e.publish(t.Context(), pub, session, r, w); err != nil || mm.calls != 1 {
		t.Fatal("private subset publish", err, mm.calls)
	}
	for _, shared := range []mattermost.ChannelSharing{"", mattermost.SharedChannel} {
		mm.channel.Shared = shared
		if e.confirmCorporate(t.Context(), task) == nil || output(roster) == nil {
			t.Fatal("unconfirmed or shared channel retained access")
		}
	}
	mm.channel.Shared = mattermost.LocalChannel
	mm.audience = noPeer
	if e.confirmCorporate(t.Context(), task) == nil || output(noPeer) == nil {
		t.Fatal("service bot left but assignment or output still accepted")
	}
	mm.audience = roster
	mm.channel.Type = "O"
	if output(roster) == nil {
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
