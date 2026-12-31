package service

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"os"
	"slices"
	"strings"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

type inputReceipts interface {
	InputReceipt(context.Context, string, string) (string, error)
	SaveInputReceipt(context.Context, string, string, string) error
}

// All values are digests. The stable slot survives an upgrade, but a change
// of source, workflow or post cannot transfer a receipt. A receipt is not a
// grant or evidence of Core admission. Only a verified read settles a PUT.
func (e *Engine) inputReceipt(ctx context.Context, key conversation.Key, id, file, initial string) string {
	store, ok := e.MM.(inputReceipts)
	secret := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
	if !ok || len(secret) < 32 || key.Source != e.SourceID || e.Bot.ID == "" {
		return ""
	}
	slot := attachments.ObjectHash([]string{e.SourceID, id, file})
	tag := func(data string) string {
		raw, _ := json.Marshal([]any{e.Bot.ID, key, id, file, data})
		return scheduleMAC([]byte(secret), "orpheus.mattermost.input.v1\x00", raw)
	}
	row, err := store.InputReceipt(ctx, e.Bot.ID, slot)
	if err == nil && row == "" && initial != "" {
		value := initial + "." + tag(initial)
		_ = store.SaveInputReceipt(ctx, e.Bot.ID, slot, value)
		row, err = store.InputReceipt(ctx, e.Bot.ID, slot)
		if row != value {
			return ""
		}
	}
	data, mac, valid := strings.Cut(row, ".")
	if err != nil || !valid || !hmac.Equal([]byte(mac), []byte(tag(data))) {
		return ""
	}
	return data
}

// Only the process that actually passed both closed reads may persist the
// baseline, and only after release. Reboot never seeds from a live post.
func (e *Engine) original(ctx context.Context, key conversation.Key, id string) checkedInput {
	c := checkedInput{key: key, id: id}
	var seed string
	for _, prior := range e.checkedInputs {
		if prior.id == id && prior.key == key {
			seed = prior.version + prior.waiting + prior.seal
		}
	}
	raw := e.inputReceipt(ctx, key, id, "", seed)
	if len(raw) != 192 || seed != "" && raw[:128] != seed[:128] {
		return c
	}
	c.version, c.waiting, c.seal = raw[:64], raw[64:128], raw[128:]
	return c
}

func (e *Engine) releasedInputs(ctx context.Context, key conversation.Key, posts []mattermost.Post) []checkedInput {
	if !e.released {
		return e.checkedInputs
	}
	var checks []checkedInput
	for _, p := range posts {
		if reviewedOrigin(key, p.ID) {
			checks = append(checks, e.original(ctx, key, p.ID))
		}
	}
	// Keep the original queued even if it disappeared from the warm scan.
	for _, c := range e.checkedInputs {
		if c.key == key && !slices.ContainsFunc(posts, func(p mattermost.Post) bool { return p.ID == c.id }) {
			checks = append(checks, c)
		}
	}
	return checks
}

// Fetch computes the hash only after membership, tools and file access were
// checked. Never send a different body under the same file ID for projection.
func (e *Engine) checkInputFile(ctx context.Context, key conversation.Key, f attachments.InputFile) error {
	if !e.released || !reviewedOrigin(key, f.PostID) {
		return nil
	}
	value := attachments.ObjectHash([]any{f.Name, f.MIME, f.Size, f.SHA256})
	var initial string
	if slices.ContainsFunc(e.checkedInputs, func(c checkedInput) bool { return c.key == key && c.id == f.PostID }) {
		// If a write fails, never promote subsequent bytes on a retry.
		first, _ := e.initialFiles.LoadOrStore([2]string{f.PostID, f.FileID}, value)
		initial = first.(string)
		if initial != value {
			return inputStep("input_file_changed")
		}
	}
	// A restarted process cannot distinguish a lost receipt from a file
	// which was never successfully downloaded. Neither can seed a digest.
	recorded := e.inputReceipt(ctx, key, f.PostID, f.FileID, initial)
	if recorded == "" {
		return inputStep("input_file_unconfirmed")
	}
	if recorded != value {
		return inputStep("input_file_changed")
	}
	return nil
}
