package service

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

// Use the directory's existing authenticated call. Send no question, response
// body, native post, session token, signature or list of unrelated identities.
func replyProjection(a agentcontract.Assignment) (map[string]any, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if err = json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	task := map[string]any{"confirmation": map[string]string{"revision": a.Confirmation.Revision, "digest": a.Confirmation.Digest}}
	for _, name := range []string{"invocation_id", "agent", "author", "readers", "provider_context", "mattermost_reply", "audience", "delivery", "delivery_journal"} {
		v, ok := obj[name]
		if !ok {
			return nil, errReplyUnconfirmed
		}
		task[name] = v
	}
	return task, nil
}

func (e *Engine) confirmReplyRoute(ctx context.Context, a agentcontract.Assignment, q ReaderQuestion, out *ReplyOutput) error {
	id, err := strconv.ParseInt(q.Author.PrincipalID, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != q.Author.PrincipalID {
		return errReplyUnconfirmed
	}
	task, err := replyProjection(a)
	if err != nil {
		return err
	}
	var recipients []string
	services := []string{}
	if a.MattermostReply.Mode == "author_dm" {
		recipients = []string{q.Author.ID, e.Bot.ID}
		services = []string{"kord"}
	}
	seen := map[string]any{"observed_at": q.ObservedAt, "bot": e.Bot.ID, "actor": q.Author.ID, "origin_chat": q.Key.Channel, "origin_thread": q.Key.Root, "origin_message": q.Post.ID, "revision": q.binding(), "roster_sha256": q.Roster, "destination": a.Delivery.Chat, "channel_type": a.Audience.ChannelType, "recipients": recipients}
	reply := map[string]any{"assignment": task, "observation": seen}
	if out != nil {
		reply["output"] = map[string]string{"session": out.Session, "run": out.Run, "message": out.Message, "text_sha256": attachments.Hash([]byte(out.Text))}
	}
	params := map[string]any{"provider": "mattermost", "agent_key": "counsel", "accounts": map[string]int64{q.Author.ID: id}, "reply": reply}
	request := uuid.NewString()
	body, err := callDirectory(ctx, request, "external.confirm_audience", params)
	if err != nil {
		return err
	}
	f, ok := exactFields(body, "request_id", "ok", "result")
	if !ok || string(f["ok"]) != "true" || string(f["request_id"]) != "\""+request+"\"" {
		return errReplyUnconfirmed
	}
	r, ok := exactFields(f["result"], "purpose", "mode", "services", "route_sha256", "observation_sha256")
	var selected []string
	if !ok || string(r["purpose"]) != "\"counsel_reply_route\"" || string(r["mode"]) != "\""+a.MattermostReply.Mode+"\"" ||
		json.Unmarshal(r["services"], &selected) != nil || selected == nil || !slices.Equal(selected, services) ||
		string(r["route_sha256"]) != "\""+attachments.ObjectHash(task)+"\"" || string(r["observation_sha256"]) != "\""+attachments.ObjectHash(params)+"\"" {
		return errReplyUnconfirmed
	}
	if age := time.Now().Unix() - q.ObservedAt; age < 0 || age >= 30 {
		return errReplyUnconfirmed
	}
	return nil
}
