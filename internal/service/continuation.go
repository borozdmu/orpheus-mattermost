package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

type priorSelection struct {
	binding   string
	selection map[string]any
	request   attachments.Request
	expected  []string
}

// Never substitute a different job if the direct predecessor is unusable.
// Return locators and message hashes. Only the current Kord thread command
// can supply the actual posts. An approved projection is not a raw file grant.
func (e *Engine) selectPrior(ctx context.Context, a agentcontract.Assignment, v *replacementSession) *priorSelection {
	prior := v.snap.Sessions[len(v.snap.Sessions)-2]
	if (prior.SandboxState != "deleting" && prior.SandboxState != "deleted") || prior.ExternalKey != v.key.External() ||
		!prior.LocalFiles || !prior.CreatedAt.Before(v.latest.CreatedAt) || len(prior.Runs) == 0 {
		return nil
	}
	run := prior.Runs[len(prior.Runs)-1]
	if uuid.Validate(prior.ID) != nil || uuid.Validate(run.ID) != nil || uuid.Validate(run.FinalMessageID) != nil || run.SessionID != prior.ID || run.Status != "completed" || run.AgentStatus != "completed" || run.CancelRequested || run.StopReason != "" ||
		run.FinishedAt == nil || run.FinishedAt.IsZero() || run.FinishedAt.After(v.latest.CreatedAt) || !e.sameRecipients(ctx, a, v, prior, run) {
		return nil
	}
	env, err := contract(prior, run)
	if err != nil || len(env.TriggerIDs) != 1 || env.Anchor != env.TriggerIDs[0] || env.Anchor == a.Delivery.Message {
		return nil
	}
	old, err := e.participantAssignment(*v.w, v.key, env)
	if err != nil {
		return nil
	}
	question, err := e.MM.Post(ctx, env.Anchor)
	if err != nil || question.ID != env.Anchor || question.UserID != a.Author.ID || question.ChannelID != v.key.Channel || question.Root() != v.key.Root || question.DeleteAt != 0 ||
		!slices.Contains(env.Versions, conversation.PostVersion(question)) {
		return nil
	}
	// Select only the final answer linked to the same completed turn. Ignore
	// unaccepted posts and never copy the rest of the fetched conversation.
	var reply, replyHash string
	for _, d := range run.Deliveries {
		if d.Status != "confirmed" || d.ReplyID == nil {
			continue
		}
		answer, err := e.MM.Post(ctx, *d.ReplyID)
		var receipt delivery.Receipt
		if err != nil || answer.ID != *d.ReplyID || answer.UserID != e.Bot.ID || answer.ChannelID != v.key.Channel || answer.Root() != v.key.Root ||
			answer.DeleteAt != 0 || answer.EditAt != 0 || json.Unmarshal(answer.Props[delivery.Property], &receipt) != nil ||
			receipt.Source != v.key.Source || receipt.Workflow != v.key.Workflow || receipt.SessionID != prior.ID || receipt.RunID != run.ID ||
			receipt.Schema != 1 || receipt.MessageID != run.FinalMessageID || receipt.Temporary || receipt.Parts != 1 || receipt.Part != 0 ||
			d.Parts != receipt.Parts || d.Part != receipt.Part || receipt.Hash != attachments.Hash([]byte(answer.Message)) {
			continue
		}
		if reply != "" {
			return nil
		}
		reply, replyHash = answer.ID, attachments.Hash([]byte(answer.Message))
	}
	if reply == "" || e.confirmCorporate(ctx, a) != nil || ctx.Err() != nil {
		return nil
	}
	selected := map[string]any{"channel": v.key.Channel, "root": v.key.Root, "current": a.Delivery.Message,
		"question": question.ID, "author": a.Author.ID, "question_hash": attachments.Hash([]byte(question.Message)),
		"answer": reply, "bot": e.Bot.ID, "answer_hash": replyHash, "ids": question.FileIDs,
		"memory": slices.Contains(v.latest.Services, "agent-memory")}
	result := &priorSelection{binding: attachments.ObjectHash([]any{prior.ID, run.ID, old.Confirmation.Digest, selected}), selection: selected}
	// Protected ingress removes the ordinary file list before signing.
	// Only an unambiguous, lossless plain-text projection can be compared
	// with an earlier signed value. A name or a fresh download alone cannot.
	parts := strings.Split(old.Text, projectionBoundary)
	if len(parts) != 1+len(question.FileIDs) || parts[0] != question.Message || len(question.FileIDs) > v.w.Files.MaxPerPost {
		return result
	}
	result.expected = parts[1:]
	result.request = attachments.Request{SourceID: v.key.Source, ChannelID: v.key.Channel, RootID: v.key.Root, BotID: e.Bot.ID, AnchorID: question.ID, Limits: v.w.Files}
	for _, id := range question.FileIDs {
		result.request.Files = append(result.request.Files, attachments.InputFile{FileID: id, PostID: question.ID, ChannelID: v.key.Channel})
	}
	return result
}

func (s *priorSelection) readInputs(ctx context.Context, source attachments.InputSource) {
	project, closeClient := localProjection(ctx)
	defer closeClient()
	inputs := []map[string]string{}
	remaining := min(s.request.Limits.MaxBatchBytes, int64(512<<10))
	for index, f := range s.request.Files {
		expected := s.expected[index]
		if expected == "" || int64(len(expected)) > remaining || ctx.Err() != nil {
			continue
		}
		info, err := source.File(ctx, f.FileID)
		if err != nil || info.ID != f.FileID || info.PostID != f.PostID || !delivery.ValidOriginalFile(info, f.ChannelID) ||
			info.Size != int64(len(expected)) || strings.SplitN(info.MIME, ";", 2)[0] != "text/plain" {
			continue
		}
		remaining -= info.Size
		verified, raw := attachments.Fetch(ctx, source, s.request, f)
		if verified.Status != "ready" || verified.MIME != info.MIME || verified.Size != info.Size || verified.SHA256 != attachments.Hash([]byte(expected)) {
			continue
		}
		text, err := project("text/plain", raw)
		if err == nil && text == expected {
			inputs = append(inputs, map[string]string{"id": f.FileID, "text": text, "sha256": verified.SHA256})
		}
	}
	s.selection["inputs"] = inputs
}
