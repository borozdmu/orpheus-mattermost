// Package delivery publishes immutable chunks and verifies Mattermost receipts.
package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	api "github.com/orpheus-agents/orpheus/client"
)

const Property = "orpheus_delivery"

var ErrConflict = errors.New("delivery receipt conflict")
var ErrUpload = errors.New("attachment requires upload recovery")

type Receipt struct {
	ReportJob      string                 `json:"report_job,omitzero"`
	ReportStage    int                    `json:"report_stage,omitzero"`
	ReportPosition int64                  `json:"report_position,omitzero"`
	Temporary      bool                   `json:"temporary,omitzero"`
	CostFooter     string                 `json:"cost_footer,omitzero"`
	Schema         int                    `json:"schema"`
	Source         string                 `json:"source"`
	Workflow       string                 `json:"workflow"`
	SessionID      string                 `json:"session_id"`
	RunID          string                 `json:"run_id"`
	MessageID      string                 `json:"message_id"`
	Part           int                    `json:"part"`
	Parts          int                    `json:"parts"`
	Hash           string                 `json:"content_sha256"`
	Attachments    []attachments.Artifact `json:"attachments"`
	RenderVersion  int                    `json:"render_version"`
	TriggerIDs     []string               `json:"trigger_post_ids,omitempty"`
	InputHash      string                 `json:"input_hash,omitempty"`
	Revision       string                 `json:"revision,omitempty"`
	InputVersions  []conversation.Version `json:"input_versions,omitempty"`
}
type Part struct {
	Receipt Receipt
	Text    string
}
type Source interface {
	Post(context.Context, string) (mattermost.Post, error)
	Thread(context.Context, string) ([]mattermost.Post, error)
	Create(context.Context, mattermost.CreatePost) (mattermost.Post, error)
	File(context.Context, string) (mattermost.FileInfo, error)
}
type Publisher struct {
	// SingleReply requires Core approval of this exact one-part answer.
	SingleReply bool
	// DirectRoot binds a single new top-level post to a verified D channel.
	DirectRoot      bool
	Journal         Journal
	Attempts        []api.DeliveryAttempt
	MM              Source
	Key             conversation.Key
	BotID           string
	Posts           []mattermost.Post
	SkipAttachments bool
	// Only signed participant answers reserve the real part before
	// observing the audience. A lost denial then leaves a durable hold.
	BeforeClaim   func(context.Context) error
	UploadPending func(context.Context, *attachments.Artifact) error
	BeforeCreate  func(context.Context) error
	Observe       func(Receipt, string, bool, error)
}

// unresolved holds other parts of this run too. A matching native receipt
// may still settle the original attempt, never authorize a second Create.
func (p *Publisher) unresolved() bool {
	return slices.ContainsFunc(p.Attempts, func(a api.DeliveryAttempt) bool {
		return a.Status == "sending" || a.Status == "uncertain"
	})
}

func (p *Publisher) Refresh(ctx context.Context) error {
	posts, e := p.MM.Thread(ctx, p.Key.Root)
	if e != nil {
		return e
	}
	p.Posts = posts
	return nil
}
func (p *Publisher) receipt(post mattermost.Post) (Receipt, bool) {
	var r Receipt
	sameRoot := post.Root() == p.Key.Root
	if p.DirectRoot {
		sameRoot = p.Key.Root == "" && post.RootID == "" && post.ID != ""
	}
	if post.UserID != p.BotID || post.ChannelID != p.Key.Channel || !sameRoot || post.DeleteAt != 0 {
		return r, false
	}
	if json.Unmarshal(post.Props[Property], &r) != nil || r.Schema != 1 || r.Source != p.Key.Source || r.Workflow != p.Key.Workflow {
		return r, false
	}
	return r, true
}
func sameKey(a, b Receipt) bool {
	return a.Source == b.Source && a.Workflow == b.Workflow && a.SessionID == b.SessionID && a.RunID == b.RunID && a.MessageID == b.MessageID && a.Part == b.Part
}
func sameArtifacts(a, b []attachments.Artifact) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ArtifactID != b[i].ArtifactID || a[i].SHA256 != b[i].SHA256 {
			return false
		}
	}
	return true
}
func (p *Publisher) find(part Part) (mattermost.Post, Receipt, bool, error) {
	var found mattermost.Post
	var receipt Receipt
	ok := false
	for _, post := range p.Posts {
		r, valid := p.receipt(post)
		if !valid || !sameKey(r, part.Receipt) {
			continue
		}
		if r.Hash != part.Receipt.Hash || attachments.Hash([]byte(post.Message)) != r.Hash || r.Parts != part.Receipt.Parts || r.RenderVersion != part.Receipt.RenderVersion || (!p.SkipAttachments && !sameArtifacts(r.Attachments, part.Receipt.Attachments)) {
			return post, r, true, ErrConflict
		}
		if ok {
			return post, r, true, ErrConflict
		}
		found, receipt, ok = post, r, true
	}
	return found, receipt, ok, nil
}
func (p *Publisher) verified(ctx context.Context, post mattermost.Post, a attachments.Artifact) (bool, error) {
	if !slices.Contains(post.FileIDs, a.FileID) {
		return false, nil
	}
	info, e := p.MM.File(ctx, a.FileID)
	if mattermost.Status(e) == 404 {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	return info.ID == a.FileID && info.PostID == post.ID, nil
}
func (p *Publisher) NoticeExists(kind, run string) bool {
	for _, post := range p.Posts {
		r, ok := p.receipt(post)
		if ok && r.MessageID == kind && r.RunID == run && r.Hash == attachments.Hash([]byte(post.Message)) {
			return true
		}
	}
	return false
}

// CompleteNotice reports completion only after its final fragment has been recorded.
func (p *Publisher) CompleteNotice(kind, run string) bool {
	for _, post := range p.Posts {
		r, ok := p.receipt(post)
		if ok && r.MessageID == kind && r.RunID == run && r.Parts > 0 && r.Part == r.Parts-1 && r.Hash == attachments.Hash([]byte(post.Message)) {
			return true
		}
	}
	return false
}
func (p *Publisher) Rejected(retained func(Receipt) bool) map[string]bool {
	ids := map[string]bool{}
	current := map[string]mattermost.Post{}
	for _, post := range p.Posts {
		current[post.ID] = post
	}
	for _, post := range p.Posts {
		r, ok := p.receipt(post)
		if !ok || r.Hash != attachments.Hash([]byte(post.Message)) {
			continue
		}
		if r.MessageID != "input_unmapped" && (r.MessageID != "input_rejected" || r.InputHash == "" || !retained(r)) {
			continue
		}
		for _, v := range r.InputVersions {
			source, exists := current[v.ID]
			if exists && slices.Contains(r.TriggerIDs, v.ID) && conversation.PostVersion(source) == v {
				ids[v.ID] = true
			}
		}
	}
	return ids
}

// Publish verifies persisted receipts first. Partial attachment creates a repair
// post with no repeated answer text. Missing uploads are reported without sandbox recovery.
func (p *Publisher) Publish(ctx context.Context, part Part) error {
	post, r, found, e := p.find(part)
	if e != nil {
		return p.preflightFailure(ctx, part.Receipt, e)
	}
	if found {
		if err := p.reconcileReceipt(ctx, r, post.ID); err != nil {
			return err
		}
		if p.SkipAttachments {
			return nil
		}
		for i, a := range r.Attachments {
			ok, e := p.verified(ctx, post, a)
			if e != nil {
				return e
			}
			if ok {
				continue
			}
			repair := part
			repair.Text = "Attachment for the answer."
			repair.Receipt.MessageID = "attachment_repair:" + part.Receipt.MessageID + ":" + a.ArtifactID
			repair.Receipt.Part = 0
			repair.Receipt.Parts = 1
			repair.Receipt.Hash = attachments.Hash([]byte(repair.Text))
			repair.Receipt.Attachments = []attachments.Artifact{part.Receipt.Attachments[i]}
			// The repair has its own receipt, so it remains idempotent after reupload.
			if e = p.publishOne(ctx, repair); e != nil {
				return e
			}
		}
		return nil
	}
	err := p.publishOne(ctx, part)
	if errors.Is(err, ErrUpload) {
		// Only a newly created, partially attached post can progress into repair.
		// An unavailable upload without a receipt must return to the coordinator.
		if _, _, found, findErr := p.find(part); findErr != nil {
			return findErr
		} else if found {
			return p.Publish(ctx, part)
		}
	}
	return err
}

func (p *Publisher) fileIDs(ctx context.Context, part Part) ([]string, error) {
	var ids []string
	for _, a := range part.Receipt.Attachments {
		info, e := p.MM.File(ctx, a.FileID)
		if e != nil && mattermost.Status(e) != 404 {
			return nil, e
		}
		if e == nil && info.PostID != "" {
			// A live foreign post is a manifest conflict; a deleted delivery needs fresh bytes.
			linked := false
			for _, post := range p.Posts {
				if post.ID == info.PostID {
					r, ok := p.receipt(post)
					if !ok || r.RunID != part.Receipt.RunID {
						return nil, ErrConflict
					}
					linked = true
				}
			}
			if !linked {
				existing, readErr := p.MM.Post(ctx, info.PostID)
				if readErr != nil && mattermost.Status(readErr) != 404 {
					return nil, readErr
				}
				if readErr == nil && existing.DeleteAt == 0 {
					return nil, ErrConflict
				}
			}
		}
		if e != nil || info.PostID != "" {
			return nil, ErrUpload
		}
		ids = append(ids, a.FileID)
	}
	return ids, nil
}

// PublishOnce reconciles one attachment and never creates a separate repair post.
func (p *Publisher) PublishOnce(ctx context.Context, part Part) error { return p.publishOne(ctx, part) }

func (p *Publisher) publishOne(ctx context.Context, part Part) (result error) {
	if p.SingleReply && (p.Journal == nil || p.BeforeCreate == nil || part.Receipt.Parts != 1 || part.Receipt.Part != 0 || len(part.Receipt.Attachments) > 0 || part.Text == "" || part.Receipt.Hash != attachments.Hash([]byte(part.Text))) {
		return ErrBinding
	}

	post, r, found, e := p.find(part)
	if e != nil {
		return p.preflightFailure(ctx, part.Receipt, e)
	}
	if found {
		if err := p.reconcileReceipt(ctx, r, post.ID); err != nil {
			return err
		}
		if p.SkipAttachments {
			return nil
		}
		for _, a := range r.Attachments {
			ok, e := p.verified(ctx, post, a)
			if e != nil {
				return e
			}
			if !ok {
				return ErrUpload
			}
		}
		return nil
	}
	if prior, ok := p.prior(part.Receipt); ok {
		switch prior.Status {
		case "confirmed":
			// A previously verified receipt remains final after deletion.
			return nil
		case "sending", "uncertain":
			return ErrUnconfirmed
		case "failed":
			if prior.Reason == "send_rejected" || prior.Reason == "audience_revoked" {
				return ErrRejected
			}
		}
	}
	attempted := false
	var reply string
	if p.Observe != nil || p.Journal != nil {
		defer func() {
			if result != nil && !attempted && !errors.Is(result, ErrUnconfirmed) && !errors.Is(result, ErrRejected) {
				_ = p.preflightFailure(ctx, part.Receipt, result)
			}
			if p.Observe != nil && (result != nil || attempted) {
				p.Observe(part.Receipt, reply, attempted, result)
			}
		}()
	}
	part.Receipt.Attachments = slices.Clone(part.Receipt.Attachments)
	if p.SkipAttachments {
		part.Receipt.Attachments = nil
	}
	// Already uploaded files retain their preflight. Sealed local files
	// are uploaded only by the owner of the actual post or repair claim.
	var ids []string
	pending := p.BeforeClaim != nil && slices.ContainsFunc(part.Receipt.Attachments, func(a attachments.Artifact) bool { return a.FileID == "" })
	if pending && p.UploadPending == nil {
		return ErrBinding
	}
	if !pending {
		var err error
		ids, err = p.fileIDs(ctx, part)
		if err != nil {
			return err
		}
	}
	key := partID(part.Receipt)
	if p.BeforeClaim != nil {
		if p.Journal == nil || p.BeforeCreate == nil {
			return ErrBinding
		}
		if p.unresolved() {
			return ErrUnconfirmed
		}
		if err := p.BeforeClaim(ctx); err != nil {
			return err
		}
	} else if p.BeforeCreate != nil {
		if err := p.BeforeCreate(ctx); err != nil {
			if errors.Is(err, ErrAudienceRevoked) {
				return p.revoke(ctx, part.Receipt)
			}
			return err
		}
	}
	claim, err := p.claim(ctx, part.Receipt)
	if err != nil {
		return err
	}
	if !claim.Send {
		return nil
	}
	uploaded := false
	check := func() error {
		if err := p.BeforeCreate(ctx); err != nil {
			id := claim.Attempt.AttemptID
			action := api.DeliveryUpdateActionSendRejected
			switch {
			case errors.Is(err, ErrAudienceRevoked):
				action = api.DeliveryUpdateActionAudienceRevoked
			case errors.Is(err, ErrCheckUnavailable):
				if uploaded {
					// Never release an attempt after an outgoing write.
					return ErrUnconfirmed
				}
				// Only this code path knows Create has never been called.
				action = api.DeliveryUpdateActionSendNotStarted
			}
			d, recordErr := p.transition(ctx, part.Receipt, id, action, "")
			if recordErr != nil || d.Attempt.AttemptID != id || d.Attempt.Status != "failed" || string(d.Attempt.Reason) != string(action) {
				return ErrUnconfirmed
			}
			if action == api.DeliveryUpdateActionAudienceRevoked {
				return ErrRejected
			}
			return err
		}
		return nil
	}
	if p.BeforeClaim != nil {
		// Both audience checks run under the same winning claim.
		if err := check(); err != nil {
			return err
		}
		if pending {
			for i := range part.Receipt.Attachments {
				file := &part.Receipt.Attachments[i]
				if file.FileID != "" {
					continue
				}
				if uploaded {
					if err := check(); err != nil {
						return err
					}
				}
				if err := p.UploadPending(ctx, file); err != nil {
					return ErrUnconfirmed
				}
				uploaded = true
			}
			ids, err = p.fileIDs(ctx, part)
			if err != nil {
				return ErrUnconfirmed
			}
		}
	}
	// Recheck immediately before the post, including after any uploads.
	if p.Journal != nil && p.BeforeCreate != nil {
		if err := check(); err != nil {
			return err
		}
	}
	attempted = true
	created, e := p.MM.Create(ctx, mattermost.CreatePost{ChannelID: p.Key.Channel, RootID: p.Key.Root, Message: part.Text, FileIDs: ids, PendingID: key[:26], Props: map[string]any{Property: part.Receipt}})
	if e != nil {
		if p.Journal != nil {
			action := api.DeliveryUpdateActionSendUnconfirmed
			status := mattermost.Status(e)
			if status == 429 {
				action = api.DeliveryUpdateActionSendRateLimited
			} else if status >= 400 && status < 500 && status != 408 {
				action = api.DeliveryUpdateActionSendRejected
			}
			_, recordErr := p.transition(ctx, part.Receipt, claim.Attempt.AttemptID, action, "")
			if recordErr != nil || action == api.DeliveryUpdateActionSendUnconfirmed {
				return ErrUnconfirmed
			}
			if action == api.DeliveryUpdateActionSendRejected {
				return ErrRejected
			}
		}
		return e
	}
	p.Posts = append(p.Posts, created)
	actual, rec, exists, e := p.find(part)
	if e != nil {
		return e
	}
	if !exists || actual.ID == "" {
		return ErrUnconfirmed
	}
	// The observer can already identify the verified Mattermost post even
	// if Core's acknowledgement is lost. Still return the confirmation error.
	reply = actual.ID
	if p.Journal != nil {
		if err := p.confirm(ctx, rec, claim.Attempt.AttemptID, actual.ID); err != nil {
			return err
		}
	}
	for _, a := range rec.Attachments {
		ok, e := p.verified(ctx, actual, a)
		if e != nil {
			return e
		}
		if !ok {
			return ErrUpload
		}
	}
	return nil
}

// Split V2 prefers text boundaries while preserving every Unicode code point.
func Split(text string, limit int) []string {
	if text == "" {
		return []string{""}
	}
	limit = max(1, limit)
	runes := []rune(text)
	var parts []string
	for len(runes) > 0 {
		n := min(limit, len(runes))
		if n < len(runes) {
			// Prefer paragraph, line, then word boundaries in the latter half.
			for _, kind := range []int{2, 1, 0} {
				cut := 0
				for i := n - 1; i >= n/2; i-- {
					if kind == 2 && i > 0 && runes[i] == '\n' && runes[i-1] == '\n' || kind == 1 && runes[i] == '\n' || kind == 0 && unicode.IsSpace(runes[i]) {
						cut = i + 1
						break
					}
				}
				if cut > 0 {
					n = cut
					break
				}
			}
		}
		parts = append(parts, string(runes[:n]))
		runes = runes[n:]
	}
	return parts
}
func Parts(key conversation.Key, sid, rid, mid, text string, render conversation.Render, files []attachments.Artifact) []Part {
	chunks := Split(text, render.MaxChars)
	if render.Version == 1 {
		// Accepted runs retain their original deterministic publication contract.
		chunks = nil
		runes := []rune(text)
		for len(runes) > 0 {
			n := min(max(1, render.MaxChars), len(runes))
			chunks = append(chunks, string(runes[:n]))
			runes = runes[n:]
		}
		if len(chunks) == 0 {
			chunks = []string{""}
		}
	}
	result := make([]Part, len(chunks))
	for i, t := range chunks {
		r := Receipt{Schema: 1, Source: key.Source, Workflow: key.Workflow, SessionID: sid, RunID: rid, MessageID: mid, Part: i, Parts: len(chunks), Hash: attachments.Hash([]byte(t)), RenderVersion: render.Version, Attachments: []attachments.Artifact{}}
		if i == 0 {
			r.Attachments = files
		}
		result[i] = Part{r, t}
	}
	return result
}
func Failure(r conversation.Run, render conversation.Render) string {
	if harnessFailure(r) {
		return "При подготовке ответа произошёл сбой."
	}
	return failureText(r, render)
}

func harnessFailure(r conversation.Run) bool {
	return r.Status == "failed" && r.Error == "harness_failed" && r.StopReason != "token_limit"
}

func failureText(r conversation.Run, render conversation.Render) string {
	if r.StopReason == "token_limit" {
		return "Token limit reached. Start a new thread to continue."
	}
	if r.Status == "cancelled" {
		return "Run cancelled."
	}
	if r.Status == "failed" {
		text := fmt.Sprintf("Run failed (%s).", r.Error)
		// Persisted render versions keep already published receipts deterministic.
		if message := strings.TrimSpace(r.ErrorMessage); render.Version >= 4 && message != "" {
			message = strings.ReplaceAll(message, "\r\n", "\n")
			message = strings.ReplaceAll(message, "\r", "\n")
			text += "\n\n> " + strings.ReplaceAll(message, "\n", "\n> ")
		}
		return text
	}
	return ""
}

// ReconcileLegacyFailure only reads old posts. Never send a missing fragment
// of a notice that could contain a model provider's diagnostic.
func (p *Publisher) ReconcileLegacyFailure(ctx context.Context, sid string, r conversation.Run, render conversation.Render, cost string) (bool, error) {
	if !harnessFailure(r) || !p.NoticeExists("run_status", r.ID) {
		return false, nil
	}
	text := failureText(r, render)
	if cost != "" {
		text += "\n\n" + cost
	}
	for i, part := range Parts(p.Key, sid, r.ID, "run_status", text, render, nil) {
		post, rec, found, err := p.find(part)
		if i == 0 && found && rec.Hash != part.Receipt.Hash {
			// Publish must still verify the complete receipt for the new text.
			return false, nil
		}
		if err != nil {
			return true, err
		}
		if !found {
			return true, ErrUnconfirmed
		}
		if err := p.reconcileReceipt(ctx, rec, post.ID); err != nil {
			return true, err
		}
	}
	return true, nil
}

// VerifyLegacyFailure is the read-only checkpoint fallback for pre-fix notices.
func (a *Audit) VerifyLegacyFailure(ctx context.Context, key conversation.Key, sid string, r conversation.Run, render conversation.Render) error {
	if !harnessFailure(r) {
		return ErrConflict
	}
	for _, part := range Parts(key, sid, r.ID, "run_status", failureText(r, render), render, nil) {
		if err := a.Verify(ctx, nil, part); err != nil {
			return err
		}
	}
	return nil
}

// ExistingArtifact recovers a verified upload from this bot's own delivery
// receipt. A reconciled run never uploads again merely because it was restarted.
func (p *Publisher) ExistingArtifact(ctx context.Context, session, run, id, sha string) (attachments.Artifact, bool, error) {
	for _, post := range p.Posts {
		r, ok := p.receipt(post)
		if !ok || r.SessionID != session || r.RunID != run || r.Hash != attachments.Hash([]byte(post.Message)) {
			continue
		}
		for _, artifact := range r.Attachments {
			if artifact.ArtifactID != id {
				continue
			}
			if artifact.SHA256 != sha {
				return artifact, false, ErrConflict
			}
			valid, err := p.verified(ctx, post, artifact)
			if err != nil {
				return artifact, false, err
			}
			if valid {
				return artifact, true, nil
			}
		}
	}
	return attachments.Artifact{}, false, nil
}
