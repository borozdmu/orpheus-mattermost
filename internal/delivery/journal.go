package delivery

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	api "github.com/orpheus-agents/orpheus/client"
)

// Journal is the existing Core operation log for one accepted, signed run.
type Journal interface {
	RecordDelivery(context.Context, string, string, uuid.UUID, api.DeliveryUpdate) (api.DeliveryDecision, error)
}

var (
	ErrAudienceRevoked  = errors.New("audience authorization revoked")
	ErrCheckUnavailable = errors.New("fresh audience check unavailable")
	ErrUnconfirmed      = errors.New("native delivery not confirmed")
	ErrRejected         = errors.New("native delivery refused")
	ErrBinding          = errors.New("unverified original delivery route")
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
	if p.SingleReply && action == "claim" {
		u.TextSHA256 = &r.Hash
	}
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

// ReconcileCancellation checks existing evidence only. Never claim or send.
// A nonempty reply identifies a native receipt with no Core attempt.
func (p *Publisher) ReconcileCancellation(ctx context.Context, part Part) (string, error) {
	post, receipt, found, err := p.find(part)
	if err != nil {
		return "", err
	}
	a, ok := p.prior(part.Receipt)
	if ok && (a.AttemptID == uuid.Nil || a.Part != part.Receipt.Part || a.Parts != part.Receipt.Parts) {
		return "", ErrUnconfirmed
	}
	if ok && a.Status == "confirmed" {
		if a.Reason != "receipt_verified" || a.ReplyID == nil || !config.ValidID(*a.ReplyID) {
			return "", ErrUnconfirmed
		}
		if !found {
			return "", nil
		}
	}
	if !found || !config.ValidID(post.ID) {
		return "", ErrUnconfirmed
	}
	if len(p.Attempts) == 0 {
		// A missing part index also decodes to zero. Require explicit receipt
		// fields and run the read-only audit on this exact post, not the thread.
		var fields struct {
			Receipt
			Part        *int           `json:"part"`
			Attachments jsontext.Value `json:"attachments"`
		}
		if post.ID == p.Key.Root || post.RootID != p.Key.Root || post.CreateAt <= 0 ||
			jsonv2.Unmarshal(post.Props[Property], &fields, jsonv2.RejectUnknownMembers(true)) != nil || fields.Part == nil || len(fields.Attachments) == 0 {
			return "", ErrUnconfirmed
		}
		// A native post ID and the part layout must each be unambiguous.
		matches := 0
		for _, other := range p.Posts {
			if other.ID == post.ID {
				matches++
				continue
			}
			if v, ok := p.receipt(other); ok && v.RunID == receipt.RunID && v.MessageID == receipt.MessageID &&
				(v.SessionID != receipt.SessionID || v.Parts != receipt.Parts || v.Part < 0 || v.Part >= receipt.Parts) {
				return "", ErrConflict
			}
		}
		if matches != 1 {
			return "", ErrConflict
		}
		audit, err := NewAudit([]mattermost.Post{post}, p.Key, p.BotID)
		if err != nil || audit.Verify(ctx, p.MM, part) != nil {
			return "", ErrUnconfirmed
		}
		return post.ID, nil
	}
	return "", p.reconcileReceipt(ctx, receipt, post.ID)
}

// AudienceRevoked is scoped to the delivery records of one accepted run.
func AudienceRevoked(attempts []api.DeliveryAttempt) bool {
	return slices.ContainsFunc(attempts, func(a api.DeliveryAttempt) bool {
		return a.Status == "failed" && a.Reason == api.DeliveryAttemptReasonAudienceRevoked
	})
}

// RevokeExport records a pre-upload refusal for this run, even if the
// manifest has no text part. It never creates a post or a claim.
func (p *Publisher) RevokeExport(ctx context.Context, sid, rid string) error {
	return p.revoke(ctx, Receipt{Source: p.Key.Source, Workflow: p.Key.Workflow, SessionID: sid, RunID: rid, MessageID: "attachment_export", Parts: 1})
}

func (p *Publisher) revoke(ctx context.Context, r Receipt) error {
	if p.Journal == nil {
		return ErrUnconfirmed
	}
	d, err := p.transition(ctx, r, uuid.New(), api.DeliveryUpdateActionAudienceRevoked, "")
	if err != nil || d.Attempt.Status != "failed" || d.Attempt.Reason != "audience_revoked" {
		return ErrUnconfirmed
	}
	return ErrRejected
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

// A repair is a separate post with its own Core attempt and reply ID.
func (p *Publisher) localReceipt(key Receipt) (mattermost.Post, Receipt, error) {
	var found mattermost.Post
	var receipt Receipt
	for _, post := range p.Posts {
		r, ok := p.receipt(post)
		if !ok || !sameKey(r, key) {
			continue
		}
		if found.ID != "" || !config.ValidID(post.ID) || r.Parts < 1 || r.Hash != attachments.Hash([]byte(post.Message)) {
			return mattermost.Post{}, Receipt{}, ErrConflict
		}
		found, receipt = post, r
	}
	if p.Journal != nil {
		prior, ok := p.prior(key)
		if found.ID == "" {
			if ok && prior.Status != "failed" {
				return mattermost.Post{}, Receipt{}, ErrUnconfirmed
			}
			return mattermost.Post{}, Receipt{}, nil
		}
		if !ok || prior.Parts != receipt.Parts || prior.Part != receipt.Part {
			return mattermost.Post{}, Receipt{}, ErrUnconfirmed
		}
		if prior.Status == "sending" || prior.Status == "uncertain" {
			// Publish can settle a visible unconfirmed attempt without a new POST.
			return mattermost.Post{}, Receipt{}, nil
		}
		if prior.Status != "confirmed" || prior.ReplyID == nil || *prior.ReplyID != found.ID {
			return mattermost.Post{}, Receipt{}, ErrUnconfirmed
		}
	}
	return found, receipt, nil
}

// ValidOriginalFile checks metadata shared by upload and receipt lookups.
// Mattermost may omit channel_id, in which case the post still binds it.
func ValidOriginalFile(info mattermost.FileInfo, channel string) bool {
	return config.ValidID(info.ID) && (info.ChannelID == "" || info.ChannelID == channel) &&
		(info.DeleteAt == nil || *info.DeleteAt == 0)
}

func (p *Publisher) localFileLinked(ctx context.Context, post mattermost.Post, id string) (bool, error) {
	if !slices.Contains(post.FileIDs, id) {
		return false, nil
	}
	info, err := p.MM.File(ctx, id)
	if err != nil || info.ID != id || info.PostID != post.ID || !ValidOriginalFile(info, p.Key.Channel) {
		return false, ErrUnconfirmed
	}
	return true, nil
}

// ConfirmedLocalFiles binds each original to a distinct live attachment on
// the answer or its own repair. An unrelated post cannot complete the set.
func (p *Publisher) ConfirmedLocalFiles(ctx context.Context, sid, rid, mid string) ([]attachments.Artifact, error) {
	if mid == "" {
		mid = "attachments_only"
	}
	key := Receipt{Source: p.Key.Source, Workflow: p.Key.Workflow, SessionID: sid, RunID: rid, MessageID: mid}
	post, answer, err := p.localReceipt(key)
	if err == nil && post.ID == "" && p.Journal == nil {
		// A legacy thread read can briefly omit a committed post. Recheck
		// before requesting the originals or issuing any upload.
		fresh := *p
		if err := fresh.Refresh(ctx); err != nil {
			return nil, ErrUnconfirmed
		}
		post, answer, err = fresh.localReceipt(key)
		if post.ID != "" {
			p.Posts = fresh.Posts
		}
	}
	if err != nil || post.ID == "" {
		return nil, err
	}
	files := slices.Clone(answer.Attachments)
	seen := make(map[string]bool, len(files))
	for i, file := range files {
		linked, err := p.localFileLinked(ctx, post, file.FileID)
		if err != nil {
			return nil, err
		}
		if !linked {
			key.MessageID = "attachment_repair:" + mid + ":" + file.ArtifactID
			repair, receipt, err := p.localReceipt(key)
			if err != nil || repair.ID == "" {
				return nil, err
			}
			if receipt.Parts != 1 || !sameArtifacts(receipt.Attachments, files[i:i+1]) {
				return nil, ErrConflict
			}
			file = receipt.Attachments[0]
			if ok, err := p.localFileLinked(ctx, repair, file.FileID); err != nil || !ok {
				return nil, err
			}
			files[i] = file
		}
		if seen[file.FileID] {
			return nil, ErrConflict
		}
		seen[file.FileID] = true
	}
	return files, nil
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
		if attempt.Reason == "send_rejected" || attempt.Reason == "audience_revoked" {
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
