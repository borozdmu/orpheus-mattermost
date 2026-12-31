package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

type counselBotDirectory struct {
	humans        *currentRoster
	owner         int
	mode          string
	checks, tools int
}

func (d *counselBotDirectory) RoundTrip(req *http.Request) (*http.Response, error) {
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()
	var q struct {
		Method string
		ID     string `json:"request_id"`
		Params struct {
			Provider string
			Agent    string `json:"agent_key"`
			Bots     map[string]map[string]int
			Tools    map[string]map[string]int `json:"tool_recipients"`
		}
	}
	if json.Unmarshal(data, &q) != nil || q.ID == "" || q.Params.Provider != "mattermost" || q.Params.Agent != "counsel" {
		d.humans.t.Fatal("wrong directory scope")
	}
	check := func(claims map[string]map[string]int) {
		pair := claims[registeredBotOne]
		if len(claims) != 1 || len(pair) != 2 || pair["bot_id"] != 71 || pair["owner_user_id"] != d.owner {
			d.humans.t.Fatal("wrong registration or owner")
		}
	}
	if q.Method != "external.confirm_bot_audience" {
		if len(q.Params.Tools) > 0 {
			d.tools++
			check(q.Params.Tools)
		}
		req.Body = io.NopCloser(bytes.NewReader(data))
		return d.humans.directory(req)
	}
	d.checks++
	check(q.Params.Bots)
	code := http.StatusOK
	var verdict any = d.mode == ""
	switch d.mode {
	case "unavailable":
		code = 503
	case "ambiguous":
		verdict = "true"
	case "wrong-correlation":
		q.ID = "other"
	}
	raw, _ := json.Marshal(map[string]any{"ok": true, "request_id": q.ID, "result": verdict})
	return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(raw))}, nil
}

func counselRole(base string, owner int) string {
	text := strings.Replace(base, "  identity_projection: {", "  identity_projection: {bot_owners_field: reader_bot_owners, ", 1)
	return strings.Replace(text, "  service_recipient:", fmt.Sprintf("  bot_recipients: [{id: %q, bot_id: 71, owner_user_id: %d}]\n  service_recipient:", registeredBotOne, owner), 1)
}
func counselLoad(t *testing.T, body string) (config.Config, error) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("WORKFLOWS_DIR", dir)
	t.Setenv("ORPHEUS_BASE_URL", "https://core.invalid")
	t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
	if err := os.WriteFile(filepath.Join(dir, "participant.md"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return config.Load()
}
func counselBase(bot string) string {
	return strings.Replace(strings.Replace(testWorkflow, bot86, bot, 1), "  verify_account_cards: true", "  verify_account_cards: true\n  connector_input: true\n  local_files: true\n  service_recipient: "+peer86, 1)
}
func TestCounselRegisteredAccess(t *testing.T) {
	fixtureOrigins(t)
	for _, owner := range []int{77, 99} {
		t.Run(fmt.Sprintf("owner_also_human_%t", owner == 77), func(t *testing.T) {
			e, _, m, k, _, src := recoveryFixture(t, 0, 48)
			base := counselBase(m.bot)
			old, err := counselLoad(t, base)
			if err != nil {
				t.Fatal(err)
			}
			oldw, err := old.Workflows[0].ForChat(k.Channel)
			if err != nil {
				t.Fatal(err)
			}
			r := &currentRoster{t: t, ids: []string{author86, reader86}}
			d := &counselBotDirectory{humans: r, owner: owner}
			accountDirectoryHTTP = &http.Client{Transport: d}
			m.users = map[string]mattermost.User{peer86: {ID: peer86, IsBot: true}, registeredBotOne: {ID: registeredBotOne, IsBot: true, Username: "orpheus"}}
			m.audience = append(m.audience, peer86, registeredBotOne)
			observe := func(w config.Workflow) error {
				_, _, err := e.confirmInputAudience(t.Context(), w, k, src.ID)
				return err
			}
			if observe(oldw) == nil || d.checks != 0 || r.checks != 0 {
				t.Fatal("unconfirmed bot admitted")
			}
			text := counselRole(base, owner)
			cfg, err := counselLoad(t, text)
			if err != nil {
				t.Fatal("combined role rejected", err)
			}
			w, err := cfg.Workflows[0].ForChat(k.Channel)
			if err != nil {
				t.Fatal(err)
			}
			if err := observe(w); err != nil || d.checks == 0 || r.checks == 0 {
				t.Fatal("missing confirmation", err)
			}
			readers, err := corporateReaders(w, m.audience)
			if err != nil || len(readers) != 3 {
				t.Fatal("wrong audience", err)
			}
			bot := 0
			for _, person := range readers {
				if person.ID == registeredBotOne && person.BotID == "71" && person.PrincipalID == fmt.Sprint(owner) {
					bot++
				}
				if person.ID == peer86 {
					t.Fatal("service bot became a user")
				}
			}
			scope, allowed, err := projectAccess(*w.Access, m.audience, author86)
			if err != nil || bot != 1 || len(allowed) != 3 {
				t.Fatal("wrong projection", err)
			}
			var ids []int
			if json.Unmarshal(scope["reader_user_ids"], &ids) != nil {
				t.Fatal("missing readers")
			}
			slices.Sort(ids)
			want := []int{42, 77}
			if owner == 99 {
				want = append(want, owner)
			}
			if !slices.Equal(ids, want) || string(scope["reader_bot_owners"]) != fmt.Sprintf(`[{"bot_id":71,"owner_user_id":%d}]`, owner) {
				t.Fatal("owner lost or promoted to employee")
			}
			for _, id := range []string{registeredBotOne, peer86} {
				if !w.Access.ReceiveOnly(id) {
					t.Fatal("bot input allowed")
				}
				if _, _, err := projectAccess(*w.Access, m.audience, id); err == nil {
					t.Fatal("accepted bot input")
				}
				for _, in := range allowed {
					if in.ID == id {
						t.Fatal("input rights granted")
					}
				}
			}
			if tools, err := participantTools(t.Context(), w, m.audience); err != nil || len(tools) != 0 || d.tools != 1 {
				t.Fatal("unchecked tools", err)
			}
			for _, mode := range []string{"revoked", "ambiguous", "unavailable", "wrong-correlation"} {
				d.mode = mode
				if observe(w) == nil {
					t.Fatal("bot verification skipped", mode)
				}
			}
			d.mode = ""
			r.denied = true
			if observe(w) == nil {
				t.Fatal("human revocation ignored")
			}
			r.denied = false
			for _, id := range []string{peer86, registeredBotOne} {
				orig := m.users[id]
				for _, p := range []mattermost.User{{ID: id, IsBot: false}, {ID: id, IsBot: true, DeleteAt: 1}, {ID: extra86, IsBot: true, Username: "orpheus"}} {
					m.users[id] = p
					if observe(w) == nil {
						t.Fatal("inactive or mismatched account accepted")
					}
				}
				m.users[id] = orig
			}
			m.audience = m.audience[:len(m.audience)-1]
			d.mode = "unavailable"
			if observe(w) != nil {
				t.Fatal("Beta alone unexpectedly failed")
			}
			m.audience = append(m.audience, extra86)
			m.users[extra86] = mattermost.User{ID: extra86, IsBot: true, Username: "orpheus"}
			d.mode = ""
			if observe(w) == nil {
				t.Fatal("unverified namesake accepted")
			}
			for name, invalid := range map[string]string{
				"duplicate":       strings.Replace(text, registeredBotOne, peer86, 1),
				"self":            strings.Replace(text, registeredBotOne, m.bot, 1),
				"alias":           strings.Replace(text, registeredBotOne, "orpheus", 1),
				"trigger":         strings.Replace(text, "draining: false", "trigger_bot_ids: ["+registeredBotOne+"]", 1),
				"wrong_field":     strings.Replace(text, "reader_bot_owners", "user_owners", 1),
				"wrong_agent":     strings.ReplaceAll(text, "agent_id: counsel", "agent_id: mark"),
				"wrong_role":      strings.Replace(text, "id: counsel-mattermost-participants", "id: other", 1),
				"no_verification": strings.Replace(text, "verify_account_cards: true", "verify_account_cards: false", 1),
				"additional":      strings.Replace(text, "bot_recipients: [", "bot_recipients: [{id: "+extra86+", bot_id: 72, owner_user_id: 99},", 1),
				"invalid_reg":     strings.Replace(text, "bot_id: 71", "bot_id: -1", 1),
				"invalid_owner":   strings.Replace(text, "owner_user_id: ", "owner_user_id: -", 1),
			} {
				if _, err := counselLoad(t, invalid); err == nil {
					t.Error("allowed invalid profile", name)
				}
			}
		})
	}
}
