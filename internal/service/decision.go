package service

import (
	"context"

	"encoding/json"

	"maps"

	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

const decisionProperty = "orpheus_decision"

type decisionAPI interface {
	delivery.Journal
	Decision(context.Context, agentcontract.DecisionRequest) ([]agentcontract.PendingDecision, error)
}

type decisionCard struct {
	key                          conversation.Key
	session, run, model, profile string
	request                      agentcontract.DecisionRequest
	item                         agentcontract.PendingDecision
}

type decisionSource struct{ delivery.Source }

func (s decisionSource) Create(ctx context.Context, post mattermost.CreatePost) (mattermost.Post, error) {
	// A question is not an assistant output. Keep its receipt out of the
	// conversation history and the exporter's answer/file receipt inventory.
	post.Props[decisionProperty] = post.Props[delivery.Property]
	delete(post.Props, delivery.Property)
	created, err := s.Source.Create(ctx, post)
	return decisionReceipt(created), err
}

func decisionReceipt(post mattermost.Post) mattermost.Post {
	if raw := post.Props[decisionProperty]; raw != nil {
		post.Props = maps.Clone(post.Props)
		post.Props[delivery.Property] = raw
	}
	return post
}

func (e *Engine) decisionRequest(ctx context.Context, w config.Workflow, key conversation.Key, s conversation.Session, run conversation.Run) (agentcontract.DecisionRequest, error) {
	var req agentcontract.DecisionRequest
	env, err := contract(s, run)
	if err != nil || run.Status != "running" || run.CancelRequested || run.SessionID != s.ID || s.ExternalKey != key.External() ||
		w.Draining || !w.ParticipantRouting || e.participantOutput(ctx, w, key, env) != nil {
		return req, delivery.ErrBinding
	}
	task, err := agentcontract.Decode(*env.AccessContext.Assignment)
	if err != nil || task.Author.ID == e.Bot.ID || w.Access.ReceiveOnly(task.Author.ID) {
		return req, delivery.ErrBinding
	}
	return agentcontract.DecisionRequest{InvocationID: task.InvocationID, AssignmentDigest: task.Confirmation.Digest,
		Actor: task.Author, Route: task.Delivery}, nil
}

func (c decisionCard) part() delivery.Part {
	// Render the exact action as literal text, including Markdown in filenames.
	fence := "```"
	for strings.Contains(c.item.Action, fence) {
		fence += "`"
	}
	text := "Подтвердите действие для этого задания\n\n" + fence + "\n" + c.item.Action + "\n" + fence + "\n\n" + agentcontract.DecisionInstructions(c.item.ID)
	id := "decision-" + c.item.ID.String()
	return delivery.Part{Text: text, Receipt: delivery.Receipt{Schema: 1, Source: c.key.Source, Workflow: c.key.Workflow,
		InputHash: attachments.ObjectHash([]string{c.request.AssignmentDigest, c.model, c.profile}),
		SessionID: c.session, RunID: c.run, MessageID: id, Parts: 1, Hash: attachments.Hash([]byte(text)), RenderVersion: 1}}
}

func (c decisionCard) matches(post mattermost.Post, bot string) bool {
	var rec delivery.Receipt
	part := c.part()
	return config.ValidID(post.ID) && post.UserID == bot && post.ChannelID == c.key.Channel && post.RootID == c.key.Root &&
		(post.Type == "" || post.Type == "slack_attachment") && post.EditAt == 0 && post.DeleteAt == 0 && post.Props["from_webhook"] == nil &&
		post.Message == part.Text && json.Unmarshal(post.Props[decisionProperty], &rec) == nil &&
		rec.MessageID == part.Receipt.MessageID && rec.InputHash == part.Receipt.InputHash &&
		rec.RunID == c.run && rec.SessionID == c.session && rec.Source == c.key.Source && rec.Workflow == c.key.Workflow &&
		rec.Hash == part.Receipt.Hash
}

// Called by the regular active-run reconciliation, including after restart.
// An unavailable decision service must not interrupt normal chat delivery.
func (e *Engine) observeDecisions(ctx context.Context, w config.Workflow, p *delivery.Publisher, s conversation.Session, run conversation.Run) {
	req, err := e.decisionRequest(ctx, w, p.Key, s, run)
	if err != nil {
		return
	}
	client, ok := e.API.(decisionAPI)
	if !ok {
		return
	}
	list := req
	list.RequestID = uuid.New()
	items, err := client.Decision(ctx, list)
	if err != nil {
		return
	}
	for _, item := range items {
		card := decisionCard{key: p.Key, session: s.ID, run: run.ID, model: s.Model, profile: s.Profile, request: req, item: item}
		out := *p
		out.Posts = nil
		for _, post := range p.Posts {
			if post.Props[decisionProperty] != nil {
				out.Posts = append(out.Posts, decisionReceipt(post))
			}
		}
		out.Journal, out.Attempts = client, slices.Clone(run.Deliveries)
		out.MM = decisionSource{p.MM}
		out.BeforeCreate = func(ctx context.Context) error {
			env, err := contract(s, run)
			if err != nil {
				return err
			}
			return e.participantOutput(ctx, w, p.Key, env)
		}
		if err := out.PublishOnce(ctx, card.part()); err != nil {
			continue
		}
		for _, post := range out.Posts {
			if card.matches(post, e.Bot.ID) && slices.ContainsFunc(out.Attempts, func(a api.DeliveryAttempt) bool {
				return a.Status == "confirmed" && a.ReplyID != nil && *a.ReplyID == post.ID
			}) {
				e.acceptText(ctx, p, card, post, client, out.BeforeCreate)
				break
			}
		}
	}
}

func decisionMessage(post mattermost.Post, bot string) bool {
	if post.UserID == bot && post.Props[decisionProperty] != nil {
		return true
	}
	_, _, ok := agentcontract.ParseDecisionText(post.Message)
	return ok && len(post.FileIDs) == 0
}

func (e *Engine) acceptText(ctx context.Context, p *delivery.Publisher, c decisionCard, prompt mattermost.Post, client decisionAPI, check func(context.Context) error) {
	if prompt.CreateAt <= 0 {
		return
	}
	for _, r := range p.Posts {
		id, choice, ok := agentcontract.ParseDecisionText(r.Message)
		if !ok || id != c.item.ID || r.UserID != c.request.Actor.ID || r.ChannelID != c.key.Channel || r.RootID != c.key.Root ||
			!config.ValidID(r.ID) || r.CreateAt <= prompt.CreateAt || r.EditAt != 0 || r.DeleteAt != 0 || r.Type != "" || len(r.FileIDs) != 0 ||
			r.Props["from_webhook"] != nil || r.Props["from_bot"] != nil || r.Props["forwarded_post"] != nil {
			continue
		}
		user, err := e.MM.User(ctx, r.UserID)
		if err != nil || user.ID != r.UserID || user.IsBot || user.DeleteAt != 0 {
			return
		}
		// Re-read both records immediately before submitting. Only Core can settle the question.
		now, err := e.MM.Post(ctx, r.ID)
		if err != nil || now.ID != r.ID || now.Message != r.Message || now.UserID != r.UserID || now.ChannelID != r.ChannelID || now.RootID != r.RootID ||
			now.CreateAt != r.CreateAt || now.EditAt != 0 || now.DeleteAt != 0 || now.Type != "" || len(now.FileIDs) != 0 || now.Props["from_webhook"] != nil || now.Props["from_bot"] != nil || now.Props["forwarded_post"] != nil {
			return
		}
		saved, err := e.MM.Post(ctx, prompt.ID)
		if err != nil || saved.ID != prompt.ID || !c.matches(saved, e.Bot.ID) || check(ctx) != nil {
			return
		}
		req := c.request
		req.RequestID, req.QuestionID, req.Decision = uuid.New(), id, choice
		_, _ = client.Decision(ctx, req)
		return
	}
}
