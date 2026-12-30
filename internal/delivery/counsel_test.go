package delivery

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	api "github.com/orpheus-agents/orpheus/client"
)

type counselJournal struct {
	actions []api.DeliveryUpdateAction
	lost    bool
}

func (j *counselJournal) RecordDelivery(_ context.Context, _, _ string, id uuid.UUID, b api.DeliveryUpdate) (api.DeliveryDecision, error) {
	j.actions = append(j.actions, b.Action)
	a := api.DeliveryAttempt{AttemptID: id, PartID: b.PartID, Part: b.Part, Parts: b.Parts, Status: "failed", Reason: api.DeliveryAttemptReason(b.Action)}
	if b.Action == "claim" {
		a.Status = "sending"
		a.Reason = "send_unconfirmed"
	}
	if j.lost && b.Action != "claim" {
		return api.DeliveryDecision{}, errors.New("missing journal acknowledgement")
	}
	return api.DeliveryDecision{Attempt: a, Send: b.Action == "claim"}, nil
}
func TestCounselBeforeWrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		late  bool
		cause error
		want  api.DeliveryUpdateAction
	}{
		{"withdrawn", false, ErrAudienceRevoked, "audience_revoked"},
		{"withdrawn after claim", true, ErrAudienceRevoked, "audience_revoked"},
		{"technical after claim", true, ErrCheckUnavailable, "send_not_started"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, mm, part := setup()
			j := new(counselJournal)
			p.Journal = j
			checks := 0
			p.BeforeCreate = func(context.Context) error {
				checks++
				if tc.late && checks == 1 {
					return nil
				}
				return tc.cause
			}
			err := p.Publish(t.Context(), part)
			if err == nil || mm.calls != 0 || len(j.actions) != checks || j.actions[len(j.actions)-1] != tc.want || AudienceRevoked(p.Attempts) != errors.Is(tc.cause, ErrAudienceRevoked) {
				t.Fatalf("err=%v actions=%v sends=%d", err, j.actions, mm.calls)
			}
			if tc.late && (checks != 2 || j.actions[0] != "claim") {
				t.Fatal("missing second check")
			}
		})
	}
}
func TestCounselExportRefusal(t *testing.T) {
	for _, lost := range []bool{false, true} {
		p, mm, _ := setup()
		j := &counselJournal{lost: lost}
		p.Journal = j
		err := p.RevokeExport(t.Context(), "session", "run")
		if len(j.actions) != 1 || j.actions[0] != "audience_revoked" || mm.calls != 0 || AudienceRevoked(p.Attempts) == lost || errors.Is(err, ErrUnconfirmed) != lost {
			t.Fatalf("lost=%v err=%v actions=%v", lost, err, j.actions)
		}
	}
}
