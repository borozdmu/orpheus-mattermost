package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

var (
	bot86    = strings.Repeat("b", 26)
	author86 = strings.Repeat("u", 26)
	reader86 = strings.Repeat("n", 26)
	peer86   = strings.Repeat("x", 26)
	extra86  = strings.Repeat("z", 26)
)

type currentRoster struct {
	*mattermost.Client
	t                                                       *testing.T
	ids                                                     []string
	profiles                                                map[string]string
	channel, kind                                           string
	denied, unavailable, badPage, missingCount, countChange bool
	countDelta, stats, checks, queries                      int
}

func (s *currentRoster) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != "GET" || req.URL.Host != "mm.invalid" || req.Body != nil {
		s.t.Fatal("unexpected transport")
	}
	path := strings.TrimPrefix(req.URL.Path, "/api/v4/")
	ch := "channels/" + s.channel
	status := 200
	var body string
	switch {
	case path == ch:
		body = fmt.Sprintf(`{"id":%q,"type":%q,"shared":false,"delete_at":0}`, s.channel, s.kind)
	case path == ch+"/stats":
		s.stats++
		body = fmt.Sprintf(`{"member_count":%d}`, len(s.ids)+s.countDelta)
		if s.countChange && s.stats > 1 {
			body = fmt.Sprintf(`{"member_count":%d}`, len(s.ids)+1)
		}
		if s.missingCount {
			body = "{}"
		}
	case path == ch+"/members":
		if req.URL.Query().Get("page") != "0" || req.URL.Query().Get("per_page") != "200" {
			s.t.Fatal("unexpected page")
		}
		items := []map[string]string{}
		for _, id := range s.ids {
			items = append(items, map[string]string{"channel_id": s.channel, "user_id": id})
		}
		if s.badPage {
			items[0]["channel_id"] = extra86
		}
		out, _ := json.Marshal(items)
		body = string(out)
	case strings.HasPrefix(path, "users/"):
		id := strings.TrimPrefix(path, "users/")
		if id == bot86 || !slices.Contains(s.ids, id) {
			s.t.Fatal("unexpected profile lookup")
		}
		s.queries++
		if s.unavailable {
			status = 503
		}
		if v, ok := s.profiles[id]; ok {
			body = v
		} else {
			body = fmt.Sprintf(`{"id":%q,"delete_at":0,"is_bot":%t}`, id, id == peer86)
		}
	default:
		s.t.Fatal("unexpected endpoint")
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// In-process simulation of the existing directory. Never resolve a person
// outside the returned roster or grant a missing permission.
func (s *currentRoster) directory(req *http.Request) (*http.Response, error) {
	defer func() { _ = req.Body.Close() }()
	var q struct {
		ID     string `json:"request_id"`
		Method string
		Params struct {
			IDs      []string `json:"external_ids"`
			Accounts map[string]int
			Tools    map[string]any `json:"tool_recipients"`
			Agent    string         `json:"agent_key"`
			Provider string
		}
	}
	if json.NewDecoder(req.Body).Decode(&q) != nil || q.ID == "" || q.Params.Agent != "counsel" || q.Params.Provider != "mattermost" {
		s.t.Fatal("directory scope")
	}
	people := map[string]int{}
	for _, id := range s.ids {
		switch id {
		case bot86, peer86:
			continue
		case reader86:
			people[id] = 77
		case author86:
			people[id] = 42
		case extra86:
			people[id] = 83
		default:
			s.t.Fatal("unknown")
		}
	}
	var result any
	switch q.Method {
	case "external.resolve_audience_accounts":
		if len(q.Params.IDs) != len(people) {
			s.t.Fatal("partial lookup")
		}
		for id := range people {
			if !slices.Contains(q.Params.IDs, id) {
				s.t.Fatal("missing person")
			}
		}
		result = people
	case "external.confirm_audience":
		s.checks++
		if len(q.Params.Accounts) != len(people) {
			s.t.Fatal("partial confirmation")
		}
		for id, uid := range people {
			if q.Params.Accounts[id] != uid {
				s.t.Fatal("remapped")
			}
		}
		result = !s.denied
		if q.Params.Tools != nil {
			result = map[string]any{"services": []string{}}
		}
	default:
		s.t.Fatal("unexpected method")
	}
	raw, _ := json.Marshal(map[string]any{"ok": true, "request_id": q.ID, "result": result})
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
}

func role86(t *testing.T, peer string) config.Config {
	t.Helper()
	folder := t.TempDir()
	text := strings.Replace(strings.Replace(testWorkflow, "private_channels: true", "private_channels: true\ngroup_messages: true", 1), "  verify_account_cards: true", "  local_files: true\n  connector_input: true\n  verify_account_cards: true", 1)
	if peer != "" {
		text = strings.Replace(text, "  local_files: true", "  service_recipient: "+peer+"\n  local_files: true", 1)
	}
	if err := os.WriteFile(filepath.Join(folder, "participant.md"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKFLOWS_DIR", folder)
	t.Setenv("ORPHEUS_BASE_URL", "https://core.invalid")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestCurrentPair(t *testing.T) {
	fixtureOrigins(t)
	for i, label := range []string{"1348", "1353"} {
		for _, kind := range []string{"P", "G"} {
			for mode := range strings.FieldsSeq("still_deleted multiple_deleted service_deleted removed active_again missing null duplicate wrong_id unavailable wrong_type author_left author_deleted bot_left incomplete missing_count duplicate_member wrong_page grant_denied swapped_before deleted_before changed_after deleted_after revoked_after unavailable_after null_after restored_after channel_changed unrelated during_claim before_claim reader_left_after service_left_after count_changed missing_before") {
				t.Run(label+"/"+kind+"/"+mode, func(t *testing.T) {
					e, core, _, _, _, _ := protectedFixture(t)
					skillDirectory(t)
					cfg := role86(t, peer86)
					data := startup86Fixture()
					// Only test metadata, no reading or sending of posts.
					r := data.req.Posts[i]
					if mode == "unrelated" {
						r.ID = strings.Repeat("j", 26)
					}
					w, err := cfg.Route(r.Channel, kind)
					if err != nil || w == nil {
						t.Fatal("route")
					}
					s := &currentRoster{Client: mattermost.New("https://mm.invalid", "fictional", time.Second), t: t, channel: r.Channel, kind: kind, profiles: map[string]string{}, ids: []string{bot86, reader86, author86, peer86}}
					s.HTTP.Transport = s
					accountDirectoryHTTP = &http.Client{Transport: localRoundTrip(s.directory)}
					e.Bot = data.me
					e.Config, e.MM, e.SourceID = cfg, s.Client, w.Mattermost.Source(e.Bot.ID)
					key := conversation.Key{Source: e.SourceID, Workflow: w.ID, Channel: r.Channel, Root: r.Root}
					env := conversation.Envelope{Source: key.Source, Workflow: key.Workflow, Channel: key.Channel, Root: key.Root, Anchor: r.ID, TriggerIDs: []string{r.ID}, Revision: w.EffectiveRevision}
					env.Request.BotID = bot86
					log := captureTrace(t, e)
					ctx := e.trace(key, r.ID).bind(t.Context())
					admit := func() error {
						var er error
						env.AccessContext, env.AccessProof, er = e.admission(ctx, *w, key, env, []mattermost.Post{{ID: r.ID, UserID: author86}})
						return er
					}
					deleted := func(id string) { s.profiles[id] = fmt.Sprintf(`{"id":%q,"delete_at":1,"is_bot":%t}`, id, id == peer86) }
					deleted(reader86)
					if admit() == nil || s.checks != 0 || log.one(t, r.ID, "route", "failed", "member_unconfirmed")["member_issue"] != "deleted" {
						t.Fatal("initial deleted profile not held")
					}
					if strings.Contains(log.String(), reader86) {
						t.Fatal("profile in trace")
					}
					clear(s.profiles)
					s.stats, s.queries = 0, 0
					reason := ""
					allow := false
					switch mode {
					case "still_deleted":
						deleted(reader86)
						reason = "deleted"
					case "multiple_deleted":
						deleted(reader86)
						deleted(author86)
						reason = "deleted"
					case "service_deleted":
						deleted(peer86)
						reason = "deleted"
					case "author_deleted":
						deleted(author86)
						reason = "deleted"
					case "removed":
						s.ids = []string{bot86, author86, peer86}
						deleted(reader86)
						allow = true
					case "missing":
						s.profiles[reader86] = fmt.Sprintf(`{"id":%q,"is_bot":false}`, reader86)
					case "null":
						s.profiles[reader86] = fmt.Sprintf(`{"id":%q,"delete_at":null,"is_bot":false}`, reader86)
					case "duplicate":
						s.profiles[reader86] = fmt.Sprintf(`{"id":%q,"delete_at":1,"delete_at":0,"is_bot":false}`, reader86)
					case "wrong_id":
						s.profiles[reader86] = fmt.Sprintf(`{"id":%q,"delete_at":1}`, author86)
						reason = "id_mismatch"
					case "wrong_type":
						s.profiles[reader86] = fmt.Sprintf(`{"id":%q,"delete_at":0,"is_bot":true}`, reader86)
						reason = "expected_human_got_bot"
					case "unavailable":
						s.unavailable = true
					case "author_left":
						s.ids = []string{bot86, reader86, peer86}
					case "bot_left":
						s.ids = s.ids[1:]
					case "incomplete":
						s.countDelta = 1
					case "count_changed":
						s.countChange = true
					case "missing_count":
						s.missingCount = true
					case "duplicate_member":
						s.ids[1] = author86
					case "wrong_page":
						s.badPage = true
					case "grant_denied":
						s.denied = true
					default:
						allow = true
					}
					log.Reset()
					err = admit()
					if !allow {
						if err == nil {
							t.Fatal("unconfirmed current status admitted")
						}
						if reason != "" && log.one(t, r.ID, "route", "failed", "member_unconfirmed")["member_issue"] != reason {
							t.Fatal("wrong reason")
						}
						if len(core.attempts) != 0 {
							t.Fatal("submission")
						}
						return
					}
					if err != nil || !slices.Equal(s.ids, env.AccessProof.AudienceSubjects) {
						t.Fatal("current roster not confirmed")
					}
					p := pending{Workflow: *w, Envelope: env, Channel: data.ch, Messages: []conversation.InputMessage{{Text: "synthetic"}}}
					p.Channel.Type = kind
					if corporateAssignment(&p) != nil {
						t.Fatal("assignment")
					}
					if mode == "swapped_before" {
						s.ids = []string{bot86, author86, peer86, extra86}
					}
					if mode == "deleted_before" {
						deleted(reader86)
					}
					if mode == "missing_before" {
						s.profiles[reader86] = fmt.Sprintf(`{"id":%q,"is_bot":false}`, reader86)
					}
					err = e.submit(ctx, key, p, nil, nil)
					if mode == "swapped_before" || mode == "deleted_before" || mode == "missing_before" {
						if len(core.attempts) != 0 {
							t.Fatal("changed roster submitted")
						}
						return
					}
					if err != nil || len(core.attempts) != 1 || s.stats < 4 || s.checks < 2 {
						t.Fatal("second check")
					}
					task, err := agentcontract.Decode(*env.AccessContext.Assignment)
					if err != nil || !task.ContinuousRun || len(task.Readers) != len(s.ids)-2 || task.InvocationID != key.Invocation(r.ID) {
						t.Fatal("binding")
					}
					if e.participantOutput(ctx, *w, key, env) != nil {
						t.Fatal("unchanged destination rejected")
					}
					switch mode {
					case "during_claim", "before_claim":
						// Existing publisher only. The transport fixture fails the test on any POST.
						checks := 0
						pub := delivery.Publisher{MM: s.Client, Journal: core, Key: key, BotID: bot86}
						if mode == "before_claim" {
							deleted(reader86)
						}
						pub.BeforeCreate = func(c context.Context) error {
							checks++
							if checks == 2 {
								deleted(reader86)
							}
							return e.participantOutput(c, *w, key, env)
						}
						part := delivery.Part{Receipt: delivery.Receipt{Source: key.Source, Workflow: w.ID, SessionID: "session", RunID: "run", MessageID: "answer", Parts: 1}}
						stop := pub.PublishOnce(ctx, part)
						if stop == nil || len(pub.Attempts) != 1 || pub.Attempts[0].Status != "failed" || pub.Attempts[0].ReplyID != nil || len(core.attempts) != 1 {
							t.Fatal("unexpected output state")
						}
						if mode == "during_claim" {
							if checks != 2 || pub.Attempts[0].Reason != "audience_revoked" {
								t.Fatal("changed roster after claim")
							}
							if !errors.Is(pub.PublishOnce(ctx, part), delivery.ErrRejected) || checks != 2 {
								t.Fatal("repeated rejected delivery")
							}
						} else if checks != 1 || pub.Attempts[0].Reason != "audience_revoked" {
							t.Fatal("missing preflight refusal")
						}
						return
					case "reader_left_after":
						s.ids = []string{bot86, author86, peer86}
					case "service_left_after":
						s.ids = []string{bot86, reader86, author86}
					case "changed_after", "unrelated":
						s.ids = []string{bot86, author86, peer86, extra86}
					case "deleted_after", "restored_after":
						deleted(reader86)
					case "revoked_after":
						s.denied = true
					case "unavailable_after":
						s.unavailable = true
					case "null_after":
						s.profiles[reader86] = fmt.Sprintf(`{"id":%q,"delete_at":null,"is_bot":false}`, reader86)
					case "channel_changed":
						s.kind = "D"
					default:
						return
					}
					err = e.participantOutput(ctx, *w, key, env)
					if mode == "unrelated" {
						if !errors.Is(err, delivery.ErrAudienceRevoked) {
							t.Fatal("roster change must also block other Counsel replies")
						}
						return
					}
					if err == nil {
						t.Fatal("output gate passed without current confirmation")
					}
					if mode == "restored_after" {
						clear(s.profiles)
						if e.participantOutput(ctx, *w, key, env) != nil || len(core.attempts) != 1 {
							t.Fatal("did not recover existing assignment")
						}
					}
				})
			}
		}
	}
}
