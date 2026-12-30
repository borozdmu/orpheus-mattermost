package service

import (
	"context"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

// Historical evidence identifies the already accepted work only. It never
// authorizes a submission or even the delivery of a previously approved answer.
// CreatedAt comes from the immutable run returned by Core, not the request.
func verifyReaderIdentity(a agentcontract.Assignment, out *ReplyOutput) error {
	now := time.Now()
	secret := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
	if out == nil {
		return a.Verify(secret, now)
	}
	if out.AcceptedAt.IsZero() || out.AcceptedAt.After(now) || a.MattermostReply == nil || out.Text == "" || out.Message == "" || out.Session == "" || out.Run == "" {
		return delivery.ErrBinding
	}
	return a.Verify(secret, out.AcceptedAt)
}

// Expose the stored result to the authenticated confirmation callback only
// during the exact signed claim. Never hold a lock across a remote call.
// On restart the record disappears. The durable journal stays authoritative.
type replyDeliveryKey struct{}
type activeReply struct {
	attempt uuid.UUID
	answer  ReplyOutput
}

func (e *Engine) storedReply(ctx context.Context, a agentcontract.Assignment) (*ReplyOutput, error) {
	binding, deliveryOnly := ctx.Value(replyDeliveryKey{}).(agentcontract.ReplyDelivery)
	if !deliveryOnly {
		return nil, verifyReaderIdentity(a, nil)
	}
	raw, ok := e.readerClaims.Load(a.Confirmation.Digest)
	if !ok {
		return nil, delivery.ErrBinding
	}
	record := raw.(activeReply)
	out := record.answer
	if binding.AttemptID != record.attempt || binding.SessionID.String() != out.Session ||
		binding.RunID.String() != out.Run || binding.FinalMessageID.String() != out.Message ||
		binding.TextSHA256 != attachments.Hash([]byte(out.Text)) || verifyReaderIdentity(a, &out) != nil {
		return nil, delivery.ErrBinding
	}
	return &out, nil
}

type readerClaim struct {
	delivery.Journal
	engine *Engine
	digest string
	answer ReplyOutput
}

func (c readerClaim) RecordDelivery(ctx context.Context, sid, rid string, id uuid.UUID, u api.DeliveryUpdate) (api.DeliveryDecision, error) {
	if u.Action != "claim" {
		return c.Journal.RecordDelivery(ctx, sid, rid, id, u)
	}
	if sid != c.answer.Session || rid != c.answer.Run || u.TextSHA256 == nil || *u.TextSHA256 != attachments.Hash([]byte(c.answer.Text)) || u.Part != 0 || u.Parts != 1 || id == uuid.Nil || c.digest == "" {
		return api.DeliveryDecision{}, delivery.ErrBinding
	}
	if _, loaded := c.engine.readerClaims.LoadOrStore(c.digest, activeReply{id, c.answer}); loaded {
		return api.DeliveryDecision{}, delivery.ErrUnconfirmed
	}
	defer c.engine.readerClaims.Delete(c.digest)
	return c.Journal.RecordDelivery(ctx, sid, rid, id, u)
}
