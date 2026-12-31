package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

// A revoked reader closes this result across restarts. A later question gets
// a new assignment, even when submitted in the same Mattermost thread.
func TestMarkRevocationAfterCalculation(t *testing.T) {
	for _, fault := range []string{"left", "replaced", "unavailable", "replaced_after_claim", "unavailable_after_claim"} {
		t.Run(fault, func(t *testing.T) { checkParticipantDelivery(t, "mark", fault) })
	}
}

func TestParticipantOutputRecovery38(t *testing.T) {
	for _, agent := range []string{"mark", "devkord", "cxassist", "finance", "counsel"} {
		for _, fault := range []string{"journal", "lost_preference_response", "both_writes", "replaced", "unavailable", "unavailable_preference", "journal_after_claim"} {
			t.Run(agent+"/"+fault, func(t *testing.T) { checkParticipantDelivery(t, agent, fault) })
		}
	}
}

type unreadableReceipt38 struct{ *uncertainRefusalStore }

func (m unreadableReceipt38) AccessRefusals(context.Context, string, string) (map[string]bool, error) {
	return nil, errors.New("preference unavailable")
}

type participantClaim38 struct {
	recovery38Core
	after   func()
	offline bool
}

func (c *participantClaim38) RecordDelivery(ctx context.Context, sid, rid string, id uuid.UUID, b api.DeliveryUpdate) (api.DeliveryDecision, error) {
	if c.offline && b.Action == "audience_revoked" {
		return api.DeliveryDecision{}, errors.New("journal unavailable")
	}
	d, err := c.recovery38Core.RecordDelivery(ctx, sid, rid, id, b)
	if err == nil && d.Send && c.after != nil {
		c.after()
		c.after = nil
	}
	return d, err
}

func checkParticipantDelivery(t *testing.T, agent, fault string) {
	skillDirectory(t)
	e, core, mm, _, key, w := protectedFixture(t)
	w.AgentID, w.ParticipantRouting, w.PrivateChannels = agent, true, true
	w.Services = []string{"kord"}
	w.Access.VerifyAccountCards = true
	w.Access.ScopeContext = map[string]any{"agent_id": agent, "policy_space_id": "participants"}
	w.Access.IdentityProjection.ActorField = "actor_user_id"
	w.Access.IdentityProjection.AudienceField = "reader_user_ids"
	w.Mattermost.BaseURL = "https://synthetic.invalid"
	key.Source = w.Mattermost.Source(e.Bot.ID)
	journal := &participantClaim38{recovery38Core: recovery38Core{core}}
	e.SourceID, e.Config.Workflows[0], e.API = key.Source, w, journal
	reader := strings.Repeat("n", 26)
	mm.audience = append(mm.audience, reader)
	poll := func() {
		t.Helper()
		e = restartReader(e)
		if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	if len(core.submitted) != 1 {
		t.Fatal("missing initial run")
	}
	finishOrdinary(core, key)
	if fault == "left" {
		// A stored veto must never be treated as evidence for a foreign assignment.
		env := core.attempts[0].Envelope
		env.Revision += "-wrong"
		e.pendingOutputRefusals.Store("held", struct{}{})
		if err := e.checkParticipantOutput(t.Context(), w, key, env, &outputRefusal{key: "held"}); !errors.Is(err, delivery.ErrBinding) {
			t.Fatal("unbound proof", err)
		}
	}
	temporary := strings.HasPrefix(fault, "unavailable")
	change := func() {
		switch {
		case fault == "unavailable_preference":
			return
		case temporary:
			mm.fail = true
		case fault == "left":
			mm.audience = mm.audience[:2]
		default:
			mm.audience[2] = strings.Repeat("z", 26)
			if fault == "journal_after_claim" {
				journal.offline = true
			}
		}
	}
	late := strings.HasSuffix(fault, "_after_claim")
	if late {
		journal.after = change
	} else {
		change()
	}
	offline := fault == "journal" || fault == "lost_preference_response" || fault == "both_writes"
	store := &uncertainRefusalStore{accessSource: mm, failBefore: fault == "both_writes", lost: fault == "lost_preference_response"}
	e.MM = store
	if fault == "unavailable_preference" {
		e.MM = unreadableReceipt38{store}
	}
	journal.offline = offline
	e = restartReader(e)
	err := e.Thread(t.Context(), w, key, mm.channel, true)
	if mm.calls != 0 || journal.after != nil {
		t.Fatal("premature publication")
	}
	e.MM = store
	mm.fail = false
	mm.audience = append(mm.audience[:2], reader)
	if fault == "journal_after_claim" {
		journal.offline = false
		if store.writes != 1 || len(mm.refusals[key.External()]) != 1 {
			t.Fatal("missing durable denial after claim")
		}
	} else if offline {
		if len(core.snapshot.Sessions[0].Runs[0].Deliveries) != 1 || store.writes != 1 {
			t.Fatal("missing fallback")
		}
		if fault == "both_writes" {
			// Both writes initially failed. Reconcile only the refusal while the receiver still holds it.
			if len(mm.refusals) != 0 {
				t.Fatal("unexpected saved refusal")
			}
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || mm.calls != 0 {
				t.Fatal("lost in-memory hold", err)
			}
		}
		rows := mm.refusals[key.External()]
		if len(rows) != 1 || len(rows[0]) != 1 || len(rows[0][0]) != 64 {
			t.Fatal("invalid private receipt")
		}
		writes := store.writes
		poll()
		if mm.calls != 0 || store.writes != writes {
			t.Fatal("refusal lost or repeated on restart")
		}
		journal.offline = false
		poll()
	} else if store.writes != 0 {
		t.Fatal("unnecessary fallback")
	}
	attempts := core.snapshot.Sessions[0].Runs[0].Deliveries
	if offline || fault == "journal_after_claim" {
		if len(attempts) != 1 || attempts[0].Status != "sending" {
			t.Fatal("uncertain claim was rewritten")
		}
	} else if len(attempts) != 1 || delivery.AudienceRevoked(attempts) == temporary {
		t.Fatal("wrong journal outcome")
	}
	if temporary {
		if !errors.Is(err, errReviewPending) || attempts[0].Reason != "send_not_started" {
			t.Fatal("missing temporary hold", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	poll()
	poll()
	want := 0
	if temporary {
		want = 1
	}
	if mm.calls != want || len(core.attempts) != 1 {
		t.Fatal("lost, reopened or repeated original answer")
	}
	appendAccessPost(mm, key, strings.Repeat("s", 26), mm.posts[0].UserID, "@orpheus independent", mm.posts[0].CreateAt+65000)
	poll()
	if len(core.submitted) != 2 {
		t.Fatal("independent question blocked")
	}
	finishOrdinary(core, key)
	s := &core.snapshot.Sessions[1]
	s.Messages[len(s.Messages)-1].Text = "new answer"
	poll()
	poll()
	if mm.calls != want+1 || mm.posts[len(mm.posts)-1].Message != "new answer" || len(core.attempts) != 2 {
		t.Fatal("wrong delivery or duplicate")
	}
}

func TestParticipantAnswerScope38(t *testing.T) {
	for _, task := range []agentcontract.Assignment{
		{DeliveryJournal: true},
		{ContinuousRun: true, ReportJob: new(agentcontract.ReportJob)},
		{ContinuousRun: true, ScheduledText: new(agentcontract.ScheduledText)},
		{ContinuousRun: true, MattermostReply: new(agentcontract.MattermostReply)},
	} {
		if participantAnswer(task) {
			t.Fatal("other delivery path captured")
		}
	}
}
