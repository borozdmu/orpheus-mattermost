package service

import (
	"context"

	"encoding/json"
	"errors"

	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

type questionCore struct {
	*accessAPI
	mu       sync.Mutex
	item     agentcontract.PendingDecision
	requests []agentcontract.DecisionRequest
	lost     bool
	onClaim  func()
	rejected uuid.UUID
	claimed  uuid.UUID
}

func (a *questionCore) RecordDelivery(ctx context.Context, sid, rid string, id uuid.UUID, b api.DeliveryUpdate) (api.DeliveryDecision, error) {
	result, err := a.fakeAPI.RecordDelivery(ctx, sid, rid, id, b)
	if err == nil && result.Send && a.onClaim != nil {
		a.claimed = id
		a.onClaim()
	}
	if err == nil && result.Attempt.Reason == "send_rejected" {
		a.rejected = id
	}
	if err == nil && result.Attempt.Status == "confirmed" {
		run := &a.snapshot.Sessions[0].Runs[0]
		run.Deliveries = append(run.Deliveries, result.Attempt)
	}
	return result, err
}

func (a *questionCore) Decision(_ context.Context, req agentcontract.DecisionRequest) ([]agentcontract.PendingDecision, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if req.QuestionID == uuid.Nil {
		if a.item.ID == uuid.Nil {
			return nil, nil
		}
		return []agentcontract.PendingDecision{a.item}, nil
	}
	if a.item.ID != req.QuestionID {
		return nil, errors.New("already decided")
	}
	a.requests = append(a.requests, req)
	a.item = agentcontract.PendingDecision{}
	if a.lost {
		return nil, errors.New("response lost")
	}
	return []agentcontract.PendingDecision{}, nil
}

type questionMM struct{ *accessSource }

func (s questionMM) Post(_ context.Context, id string) (mattermost.Post, error) {
	for _, p := range s.posts {
		if p.ID == id {
			return p, nil
		}
	}
	return mattermost.Post{}, errors.New("missing card")
}

type questionFixture struct {
	e    *Engine
	core *questionCore
	mm   *accessSource
	key  conversation.Key
	w    config.Workflow
	task agentcontract.Assignment
}

func showQuestion(t *testing.T, agent string) *questionFixture {
	t.Helper()
	f := setupQuestion(t, agent)
	e, a, mm, key, w, core := f.e, f.core.accessAPI, f.mm, f.key, f.w, f.core
	for range 2 {
		if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(mm.posts) != 2 || len(a.attempts) != 1 {
		t.Fatalf("posts=%d admissions=%d", len(mm.posts), len(a.attempts))
	}
	p := mm.posts[1]
	if p.Props[delivery.Property] != nil || p.Props["attachments"] != nil || !strings.Contains(p.Message, agentcontract.DecisionInstructions(core.item.ID)) {
		t.Fatal("missing plain prompt")
	}
	return f
}

func TestGroupChangeWhileClaimingQuestion(t *testing.T) {
	f := setupQuestion(t, "new-receiver")
	f.core.onClaim = func() { f.mm.audience = f.mm.audience[:2] }
	for range 2 {
		if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.mm.posts) != 1 || len(f.core.requests) != 0 || f.core.claimed == uuid.Nil || f.core.rejected != f.core.claimed {
		t.Fatalf("posts=%d claimed=%v rejected=%v", len(f.mm.posts), f.core.claimed, f.core.rejected)
	}
}

func setupQuestion(t *testing.T, agent string) *questionFixture {
	t.Helper()
	e, a, mm, _, key, w := protectedFixture(t)
	corporateDirectory(t)
	w.Services = []string{"kord"}
	w.AgentID, w.PrivateChannels, w.ParticipantRouting = agent, true, true
	if agent == "new-receiver" {
		w.GroupMessages = true
		mm.channel.Type = "G"
		peer := strings.Repeat("m", 26)
		mm.audience = append(mm.audience, peer)
		w.Access.IdentityProjection.Subjects[peer] = config.SubjectID("78")
	}
	w.Mattermost.BaseURL = "https://synthetic.invalid"
	e.SourceID = w.Mattermost.Source(e.Bot.ID)
	key.Source = e.SourceID
	w.Access.VerifyAccountCards = true
	w.Access.ScopeContext = map[string]any{"agent_id": agent, "policy_space_id": "participants"}
	w.Access.IdentityProjection.ActorField = "actor_user_id"
	w.Access.IdentityProjection.AudienceField = "reader_user_ids"
	delete(w.Access.IdentityProjection.Subjects, "nnnnnnnnnnnnnnnnnnnnnnnnnn")
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(a.snapshot.Sessions) != 1 {
		t.Fatal("missing initial assignment", err)
	}
	s := &a.snapshot.Sessions[0]
	s.ExternalKey = key.External()
	r := &s.Runs[0]
	core := &questionCore{accessAPI: a, item: agentcontract.PendingDecision{ID: uuid.New(), Action: "Создать файл report.csv"}}
	e.MM, e.API = questionMM{mm}, core
	e.setCorporateConfig(config.Config{Workflows: []config.Workflow{w}})
	env, err := contract(*s, *r)
	if err != nil {
		t.Fatal(err)
	}
	task, err := agentcontract.Decode(*env.AccessContext.Assignment)
	if err != nil {
		t.Fatal(err)
	}
	return &questionFixture{e, core, mm, key, w, task}
}

func TestDecisionTextAuthor(t *testing.T) {
	for _, agent := range []string{"devkord", "mark", "counsel", "finance", "cxassist", "new-receiver"} {
		for _, scenario := range []string{"yes", "no", "ordinary", "wrong-author", "wrong-thread", "edited", "deleted", "webhook", "wrong-question", "old", "lost", "file", "changed-prompt"} {
			t.Run(agent+"/"+scenario, func(t *testing.T) {
				f := showQuestion(t, agent)
				id := f.core.item.ID
				prompt := f.mm.posts[1]
				text := "да " + id.String()
				if scenario == "no" {
					text = "нет " + id.String()
				}
				appendAccessPost(f.mm, f.key, strings.Repeat("x", 26), f.task.Author.ID, text, prompt.CreateAt+1)
				r := &f.mm.posts[2]
				switch scenario {
				case "wrong-author":
					r.UserID = strings.Repeat("z", 26)
				case "wrong-thread":
					r.RootID = strings.Repeat("z", 26)
				case "edited":
					r.EditAt = r.CreateAt + 1
				case "deleted":
					r.DeleteAt = r.CreateAt + 1
				case "webhook":
					r.Props = map[string]json.RawMessage{"from_webhook": json.RawMessage("true")}
				case "ordinary":
					r.Message = "да"
				case "wrong-question":
					r.Message = "да " + uuid.NewString()
				case "old":
					r.CreateAt = prompt.CreateAt - 1
				case "lost":
					f.core.lost = true
				case "file":
					r.FileIDs = []string{strings.Repeat("f", 26)}
				case "changed-prompt":
					f.mm.posts[1].Message = "other"
				}
				for range 2 {
					if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "yes" || scenario == "no" || scenario == "lost" {
					if len(f.core.requests) != 1 || len(f.core.attempts) != 1 {
						t.Fatalf("requests %d admissions %d", len(f.core.requests), len(f.core.attempts))
					}
					q := f.core.requests[0]
					if q.QuestionID != id || q.Actor != f.task.Author || q.Route != f.task.Delivery || q.InvocationID != f.task.InvocationID || q.AssignmentDigest != f.task.Confirmation.Digest || (q.Decision == "decline") != (scenario == "no") {
						t.Fatal("wrong decision")
					}
				} else if len(f.core.requests) != 0 {
					t.Fatal("unbound decision")
				}
			})
		}
	}
}

func TestDecisionNotANewRequest(t *testing.T) {
	e, core, mm, key, w := participantFollowUpFor(t, false, "finance")
	last := &mm.posts[len(mm.posts)-1]
	last.Message = "да " + uuid.NewString()
	last.FileIDs = nil
	before := len(core.attempts)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(core.attempts) != before {
		t.Fatal("decision text started another request")
	}
}

func TestGroupDecisionChecksReaders(t *testing.T) {
	f := showQuestion(t, "new-receiver")
	if f.task.ContinuousRun || !f.task.DeliveryJournal || len(f.task.Readers) != 2 || f.task.Audience.ChannelType != "G" {
		t.Fatal("expected ordinary group with two readers")
	}
	f.mm.audience = f.mm.audience[:2]
	s := f.core.snapshot.Sessions[0]
	if _, err := f.e.decisionRequest(t.Context(), f.w, f.key, s, s.Runs[0]); err == nil {
		t.Fatal("old group used after member removal")
	}
}

type changingGroupMM struct {
	questionMM
	prompt string
}

func (s changingGroupMM) Post(ctx context.Context, id string) (mattermost.Post, error) {
	post, err := s.questionMM.Post(ctx, id)
	if id == s.prompt {
		s.audience = s.audience[:2]
	}
	return post, err
}

func TestGroupDecisionRecheckOnSubmit(t *testing.T) {
	f := showQuestion(t, "new-receiver")
	prompt := f.mm.posts[1]
	appendAccessPost(f.mm, f.key, strings.Repeat("x", 26), f.task.Author.ID, "да "+f.core.item.ID.String(), prompt.CreateAt+1)
	f.e.MM = changingGroupMM{questionMM{f.mm}, prompt.ID}
	if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(f.mm.audience) != 2 || len(f.core.requests) != 0 {
		t.Fatalf("audience=%d submitted=%d", len(f.mm.audience), len(f.core.requests))
	}
}
