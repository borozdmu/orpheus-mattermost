package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

type completedBotSchedule struct{ API }

func (completedBotSchedule) CompletedScheduleText(context.Context, uuid.UUID, uuid.UUID) (string, error) {
	return "synthetic reply", nil
}

func TestScheduleOwnerBot(t *testing.T) {
	for _, tc := range []string{"actor", "reader", "two bots", "two humans", "duplicate bot ID"} {
		t.Run(tc, func(t *testing.T) {
			skillDirectory(t)
			e, core, mm, _, key, _ := protectedFixture(t)
			// Reuse a validated participant workflow. Resolve human cards on each read.
			w := skillWorkflow(t, "finance", "original", "", "", mm)
			w.IncludeIDs = nil
			w.Access.IdentityProjection.Subjects = nil
			e.SourceID = w.Mattermost.Source(e.Bot.ID)
			e.Config.Workflows[0], e.MM = w, localSource{mm}
			now := time.Now().UTC()
			p := registeredOccurrence{
				Schedule: uuid.New(), Occurrence: uuid.New(), WorkspaceID: uuid.New(), DispatchKey: uuid.New(),
				Source: e.SourceID, Agent: w.AgentID, Actor: mm.posts[0].UserID, Principal: "42",
				Slot: now.Add(-time.Hour).Truncate(time.Microsecond), AuthorizedAt: now, ValidUntil: now.Add(time.Minute),
				AudienceMode: "participants", RootID: key.Root, Chat: key.Channel, Text: "synthetic", RenderedPrefix: "test ",
				CoreLaunch: &coreLaunch{Profile: "test", Template: "test"},
			}
			participantLaunch(p)
			binding := e.Config.Workflows[0].Access
			binding.IdentityProjection.BotOwnersField = "reader_bot_owners"
			human := strings.Repeat("n", 26)
			owner := "77"
			if tc == "actor" {
				owner = p.Principal
			} else {
				mm.audience = append(mm.audience, human)
			}
			binding.BotRecipients = []config.BotRecipient{{ID: registeredBotOne, BotID: config.SubjectID("17"), OwnerUserID: config.SubjectID(owner)}}
			mm.users = registeredBotUsers()
			mm.audience = append(mm.audience, registeredBotOne)
			if tc == "two bots" || tc == "duplicate bot ID" {
				binding.BotRecipients = append(binding.BotRecipients, config.BotRecipient{ID: registeredBotTwo, BotID: config.SubjectID("18"), OwnerUserID: config.SubjectID("77")})
				mm.audience = append(mm.audience, registeredBotTwo)
				if tc == "duplicate bot ID" {
					binding.BotRecipients[1].BotID = config.SubjectID("17")
				}
			}
			if tc == "two humans" {
				mm.audience = append(mm.audience, strings.Repeat("x", 26))
			}
			allowPeople, allowBot := true, true
			var botChecks int
			accountDirectoryHTTP = &http.Client{Transport: localRoundTrip(func(r *http.Request) (*http.Response, error) {
				defer func() {
					if err := r.Body.Close(); err != nil {
						t.Error(err)
					}
				}()
				var q struct {
					ID     string `json:"request_id"`
					Method string
					Params struct {
						IDs  []string `json:"external_ids"`
						Bots map[string]struct {
							Bot   int `json:"bot_id"`
							Owner int `json:"owner_user_id"`
						}
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					return nil, err
				}
				var result any = allowPeople
				switch q.Method {
				case "external.resolve_audience_accounts":
					accounts := map[string]int{}
					for _, id := range q.Params.IDs {
						switch id {
						case p.Actor:
							accounts[id] = 42
						case human, strings.Repeat("x", 26):
							accounts[id] = 77
						default:
							t.Fatal("unexpected human")
						}
					}
					result = accounts
				case "external.confirm_audience":
				case "external.confirm_bot_audience":
					botChecks++
					b := q.Params.Bots[binding.BotRecipients[0].ID]
					ok := allowBot && b.Bot == 17 && ((owner == "77" && b.Owner == 77) || (owner == "42" && b.Owner == 42))
					if tc == "two bots" {
						second := q.Params.Bots[registeredBotTwo]
						ok = ok && second.Bot == 18 && second.Owner == 77
					}
					result = ok
				default:
					t.Errorf("unexpected method %s", q.Method)
					result = false
				}
				raw, _ := json.Marshal(map[string]any{"ok": true, "request_id": q.ID, "result": result})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})}
			access, err := e.scheduleWitness(t.Context(), p, time.Now())
			if tc == "two humans" || tc == "duplicate bot ID" {
				if err == nil {
					t.Fatal("duplicate account admitted")
				}
				return
			}
			if err != nil {
				t.Fatal("admission", err)
			}
			task, err := agentcontract.Decode(*access.Assignment)
			if err != nil || !p.matches(task, p.AuthorizedAt) {
				t.Fatal("wrong accepted assignment", err)
			}
			v := acceptedScheduleDelivery{
				ScheduleID: p.Schedule.String(), OccurrenceID: p.Occurrence.String(),
				RegistrationSHA256: strings.Repeat("1", 64), TargetSHA256: strings.Repeat("2", 64), IntentSHA256: strings.Repeat("3", 64),
				DispatchKey: p.DispatchKey.String(), WorkspaceID: p.WorkspaceID.String(),
				ScheduledAt: p.Slot.UTC().Format(deliverySlotFormat), AuthorizedAt: p.AuthorizedAt,
				AssignmentDigest: task.Confirmation.Digest, SessionID: uuid.NewString(), RunID: uuid.NewString(),
			}
			raw, _ := json.Marshal([]string{scheduleFingerprint([]byte("synthetic reply")), scheduleFingerprint([]byte("[]"))})
			e.API = completedBotSchedule{e.API}
			check := func(want bool) {
				t.Helper()
				before := botChecks
				got, ok := e.deliveryClaims(t.Context(), p, v, scheduleFingerprint(raw))
				if ok != want {
					t.Fatalf("delivery evidence=%v, want %v", ok, want)
				}
				if !ok {
					return
				}
				if botChecks <= before {
					t.Fatal("no current registration check")
				}
				actor := deliveryReader{p.Actor, p.Principal, ""}
				readers := []deliveryReader{actor}
				if tc != "actor" {
					readers = append(readers, deliveryReader{human, "77", ""})
				}
				readers = append(readers, deliveryReader{registeredBotOne, owner, "17"})
				if got["owner"] != actor || !slices.Equal(got["readers"].([]deliveryReader), readers) || !slices.Equal(got["recipients"].([]deliveryReader), readers) {
					t.Fatal("wrong owner or recipients")
				}
			}
			if tc == "two bots" {
				check(false)
				return
			}
			check(true)
			allowBot = false
			check(false)
			allowBot = true
			allowPeople = false
			check(false)
			allowPeople = true
			binding.BotRecipients[0].OwnerUserID = config.SubjectID("999")
			check(false)
			binding.BotRecipients[0].OwnerUserID = config.SubjectID(owner)
			binding.BotRecipients[0].BotID = config.SubjectID("18")
			check(false)
			binding.BotRecipients[0].BotID = config.SubjectID("17")
			mm.audience[len(mm.audience)-1] = registeredBotTwo
			binding.BotRecipients[0].ID = registeredBotTwo
			check(false) // same registered number and owner, different Mattermost account
			binding.BotRecipients[0].ID = registeredBotOne
			check(false)
			mm.audience[len(mm.audience)-1] = registeredBotOne
			check(true)
			if len(core.attempts) != 0 || mm.calls != 0 {
				t.Fatal("unexpected submission or post")
			}
		})
	}
}
