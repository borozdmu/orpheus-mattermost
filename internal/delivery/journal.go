package delivery

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	api "github.com/orpheus-agents/orpheus/client"
)

// Journal is the existing Core operation log for one accepted, signed run.
type Journal interface {
	RecordDelivery(context.Context, string, string, uuid.UUID, api.DeliveryUpdate) (api.DeliveryDecision, error)
}

var (
	ErrUnconfirmed = errors.New("native delivery not confirmed")
	ErrRejected    = errors.New("native delivery refused")
	ErrBinding     = errors.New("unverified original delivery route")
)

func partID(r Receipt) string {
	// This is also the original pending_post_id. Do not mix in body or filenames.
	return attachments.ObjectHash([]any{r.Source, r.Workflow, r.SessionID, r.RunID, r.MessageID, r.Part})
}
func (p *Publisher) prior(r Receipt) (api.DeliveryAttempt, bool) {
	if p.Journal != nil {
		key := partID(r)
		for _, v := range p.Attempts {
			if v.PartID == key {
				return v, true
			}
		}
	}
	return api.DeliveryAttempt{}, false
}

func (p *Publisher) transition(ctx context.Context, r Receipt, id uuid.UUID, action api.DeliveryUpdateAction, reply string) (api.DeliveryDecision, error) {
	u := api.DeliveryUpdate{PartID: partID(r), Part: r.Part, Parts: r.Parts, Action: action}
	if reply != "" {
		u.ReplyID = &reply
	}
	got, err := p.Journal.RecordDelivery(ctx, r.SessionID, r.RunID, id, u)
	a := got.Attempt
	if err != nil || a.PartID != u.PartID || a.Part != r.Part || a.Parts != r.Parts || a.AttemptID == uuid.Nil ||
		!a.Status.Valid() || !a.Reason.Valid() || got.Send && (action != "claim" || a.AttemptID != id || a.Status != "sending") ||
		a.Status == "confirmed" && (a.ReplyID == nil || !config.ValidID(*a.ReplyID)) {
		return api.DeliveryDecision{}, ErrUnconfirmed
	}
	p.Attempts = slices.DeleteFunc(p.Attempts, func(x api.DeliveryAttempt) bool { return x.PartID == a.PartID })
	p.Attempts = append(p.Attempts, a)
	return got, nil
}

func (p *Publisher) claim(ctx context.Context, r Receipt) (api.DeliveryDecision, error) {
	if p.Journal == nil {
		return api.DeliveryDecision{Send: true}, nil
	}
	got, err := p.transition(ctx, r, uuid.New(), "claim", "")
	if err != nil || got.Send || got.Attempt.Status == "confirmed" {
		return got, err
	}
	if got.Attempt.Status == "failed" {
		return got, ErrRejected
	}
	return got, ErrUnconfirmed
}

func (p *Publisher) confirm(ctx context.Context, r Receipt, id uuid.UUID, reply string) error {
	if !config.ValidID(reply) {
		return ErrUnconfirmed
	}
	d, err := p.transition(ctx, r, id, "receipt_verified", reply)
	if err != nil || d.Attempt.Status != "confirmed" || d.Attempt.AttemptID != id || d.Attempt.ReplyID == nil || *d.Attempt.ReplyID != reply {
		return ErrUnconfirmed
	}
	return nil
}

// A new process may see an authentic post after the creating process lost its
// response. Settle that attempt without reissuing Create or trusting a new post.
func (p *Publisher) reconcileReceipt(ctx context.Context, r Receipt, reply string) error {
	prior, ok := p.prior(r)
	if !ok {
		return nil
	}
	if prior.Status == "confirmed" {
		if prior.ReplyID == nil || *prior.ReplyID != reply {
			return ErrConflict
		}
		return nil
	}
	if prior.Status != "sending" && prior.Status != "uncertain" {
		return ErrConflict
	}
	err := p.confirm(ctx, r, prior.AttemptID, reply)
	if p.Observe != nil {
		p.Observe(r, reply, false, err)
	}
	return err
}
func (p *Publisher) preflightFailure(ctx context.Context, r Receipt, cause error) error {
	if p.Journal == nil {
		return cause
	}
	if _, ok := p.prior(r); ok {
		return cause
	}
	action := api.DeliveryUpdateActionPreSendCheck
	switch {
	case errors.Is(cause, ErrBinding):
		action = api.DeliveryUpdateActionOutputBindingInvalid
	case errors.Is(cause, ErrConflict):
		action = api.DeliveryUpdateActionReceiptConflict
	case errors.Is(cause, ErrUpload):
		action = api.DeliveryUpdateActionAttachmentMissing
	}
	_, _ = p.transition(ctx, r, uuid.New(), action, "")
	return cause
}

// Local files are uploaded before Publish. Respect the same first-part
// receipt here so a lost response never triggers a second upload, and a
// deleted confirmed post does not become an attachment failure notice.
func (p *Publisher) CheckLocalExport(sid, rid, mid string) (bool, error) {
	if mid == "" {
		mid = "attachments_only"
	}
	key := Receipt{Source: p.Key.Source, Workflow: p.Key.Workflow, SessionID: sid, RunID: rid, MessageID: mid}
	attempt, ok := p.prior(key)
	if !ok {
		return false, nil
	}
	switch attempt.Status {
	case "failed":
		if attempt.Reason == "send_rejected" {
			return false, ErrRejected
		}
		return false, nil
	case "confirmed", "sending", "uncertain":
		for _, post := range p.Posts {
			r, valid := p.receipt(post)
			if !valid || !sameKey(r, key) {
				continue
			}
			if attempt.Parts != r.Parts || r.Hash != attachments.Hash([]byte(post.Message)) ||
				attempt.Status == "confirmed" && (attempt.ReplyID == nil || *attempt.ReplyID != post.ID) {
				return false, ErrConflict
			}
			return false, nil
		}
		if attempt.Status == "confirmed" {
			return true, nil
		}
	}
	return false, ErrUnconfirmed
}
