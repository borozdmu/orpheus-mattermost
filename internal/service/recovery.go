package service

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

// References only. No transcript, old token, file path or old environment
// is carried in the new request. The hook must read each current post again.
type recoveryPost struct {
	ID    string   `json:"post_id"`
	Edit  int64    `json:"edit_at"`
	Hash  string   `json:"sha256"`
	Files []string `json:"files,omitempty"`
}
type recoveryTurn struct {
	Request string         `json:"request_id"`
	Run     string         `json:"run_id"`
	Inputs  []recoveryPost `json:"inputs"`
	Results []recoveryPost `json:"results,omitempty"`
}
type recoveryPlan struct {
	Conversation string         `json:"conversation_id"`
	Anchor       string         `json:"anchor"`
	Author       string         `json:"author"`
	Source       string         `json:"source"`
	ChannelType  string         `json:"channel_type"`
	Team         string         `json:"team"`
	Count        int            `json:"count"`
	Members      string         `json:"members"`
	Observed     int64          `json:"observed"`
	Current      []recoveryPost `json:"current"`
	Turns        []recoveryTurn `json:"turns"`
}

func recoveryReference(post mattermost.Post) recoveryPost {
	return recoveryPost{post.ID, post.EditAt, attachments.Hash([]byte(post.Message)), post.FileIDs}
}

// A live channel alone cannot prove the team of an older private assignment.
// D and G have no team. Public channels bind it in the signed group.
func signedHistoryChannel(a agentcontract.Assignment, ch mattermost.Channel) bool {
	if a.Audience.ChannelType != ch.Type || !ch.ActiveLocal(a.Audience.ChannelID) {
		return false
	}
	switch ch.Type {
	case "P":
		return a.Audience.Kind == "exact" && a.MattermostTeamID == ch.TeamID && config.ValidID(ch.TeamID)
	case "O":
		return a.Audience.Kind == "team-current" && len(a.Audience.Groups) == 1 && a.Audience.Groups[0].TeamID == ch.TeamID
	case "D", "G":
		return ch.TeamID == "" && a.MattermostTeamID == ""
	}
	return false
}

// Seal a private copy for comparison. The normal submission is sealed again
// after selecting attachments, without copying any previous authorization.
func (e *Engine) historyAssignment(p pending) (agentcontract.Assignment, bool) {
	env := p.Envelope
	if env.AccessContext == nil || env.AccessProof == nil || env.AccessProof.Audience == nil || p.Workflow.Access == nil {
		return agentcontract.Assignment{}, false
	}
	access := *env.AccessContext
	p.Envelope.AccessContext = &access
	if corporateAssignment(&p) != nil {
		return agentcontract.Assignment{}, false
	}
	a, err := e.signedThreadInput(p.Workflow, env.Key(), p.Envelope)
	return a, err == nil && recoveryFilesBound(env, a.Attachments) && signedHistoryChannel(a, p.Channel) && !a.Confirmation.ObservedAt.Before(time.Now().Add(-time.Minute))
}

// Select only the last deleted workspace. A gap must not join unrelated jobs.
func (e *Engine) recoveryPlan(p pending, s *conversation.Session, posts []mattermost.Post, current agentcontract.Assignment, plan recoveryPlan) string {
	w, env := p.Workflow, p.Envelope
	key := env.Key()
	if s == nil || p.Session != "" || p.Run != "" || s.SandboxState != "deleted" || s.LocalFiles || s.ExternalKey != key.External() ||
		s.Latest() == nil || p.Predecessor != s.Latest().ID || !w.ParticipantRouting || w.Access == nil || w.Access.LocalPolicy() || w.Access.ConnectorInput ||
		w.Access.LocalFiles || w.TranscribeVoice || w.Draining || env.Report != nil || !slices.Contains(w.Services, "kord") ||
		!slices.Equal(slices.Sorted(slices.Values(s.Services)), slices.Sorted(slices.Values(w.Services))) || !p.Channel.ActiveLocal(key.Channel) {
		return ""
	}
	replies := map[string][]mattermost.Post{}
	byID := map[string]mattermost.Post{}
	for _, post := range posts {

		if _, dup := byID[post.ID]; dup {
			return ""
		}
		byID[post.ID] = post
		if raw := post.Props[delivery.Property]; post.UserID == e.Bot.ID && raw != nil {
			var rc delivery.Receipt
			if json.Unmarshal(raw, &rc) == nil && rc.SessionID == s.ID {
				replies[rc.RunID] = append(replies[rc.RunID], post)
			}
		}
	}
	for _, id := range env.TriggerIDs {
		post, ok := byID[id]
		if !ok || !validRecoveryPost(post, key, current.Author.ID) || !slices.Contains(env.Versions, conversation.PostVersion(post)) {
			return ""
		}
		plan.Current = append(plan.Current, recoveryReference(post))
	}
	grouped := map[string][]conversation.Message{}
	for _, m := range s.Messages {
		grouped[m.RunID] = append(grouped[m.RunID], m)
	}
	seen := map[string]bool{}
	for i, r := range s.Runs {
		if !r.Terminal() || r.Number != i+1 || r.SessionID != s.ID || seen[r.ID] {
			return ""
		}
		seen[r.ID] = true
		single := *s
		single.Messages = grouped[r.ID]
		old, err := protectedContract(&single, &r, w, key)
		if err != nil || old.Kind != "initial" || old.LocalFiles || old.ConnectorInput || old.Report != nil ||
			!w.RecoveryRevision(old.Revision) || !reflect.DeepEqual(old.AccessProof, env.AccessProof) {
			return ""
		}
		prior, err := e.signedThreadInput(w, key, old)
		if err != nil || !recoveryFilesBound(old, prior.Attachments) || prior.Author != current.Author || !slices.Equal(prior.Readers, current.Readers) ||
			!reflect.DeepEqual(prior.ProviderContext, current.ProviderContext) || prior.ContinuousRun != current.ContinuousRun ||
			prior.InvocationID == current.InvocationID || prior.Confirmation.ObservedAt.After(current.Confirmation.ObservedAt) {
			return ""
		}
		if !signedHistoryChannel(prior, p.Channel) {
			return ""
		}
		turn := recoveryTurn{Request: prior.InvocationID.String(), Run: r.ID}
		var texts []string
		for _, m := range single.Messages {
			if m.Role != "user" {
				continue
			}
			if m.Delivery != "delivered" || m.Error != "" || len(texts) >= len(old.TriggerIDs) {
				return ""
			}
			id := old.TriggerIDs[len(texts)]
			post, ok := byID[id]
			_, body, hasBody := strings.Cut(m.Text, "\n---\n")
			if !ok || seen[id] || !validRecoveryPost(post, key, current.Author.ID) || slices.Contains(env.TriggerIDs, id) ||
				!slices.Contains(old.Versions, conversation.PostVersion(post)) || !strings.HasPrefix(m.Text, "---\nkind: thread\npost_id: "+id+"\n") ||
				!hasBody || body != post.Message+"\n\n" {
				return ""
			}
			last := len(texts)+1 == len(old.TriggerIDs)
			if conversation.HasMetadata(m.Metadata) != last || last && m.ExternalKey != key.MessageKey(old.Anchor) || !last && m.ExternalKey != "" {
				return ""
			}
			seen[id] = true
			texts = append(texts, m.Text)
			for _, fileID := range post.FileIDs {
				if !slices.ContainsFunc(old.Request.Files, func(file attachments.InputFile) bool {
					return file.PostID == post.ID && file.FileID == fileID && file.Status == ""
				}) {
					return ""
				}
			}
			turn.Inputs = append(turn.Inputs, recoveryReference(post))
		}
		if len(texts) != len(old.TriggerIDs) || len(texts) == 0 || old.TriggerIDs[0] != old.Anchor || strings.Join(texts, "\n\n") != prior.Text {
			return ""
		}
		// A historical assignment without the signed opt-in cannot acquire a receipt.
		if prior.UsesDeliveryJournal() {
			turn.Results = recoveryResults(old, e.Bot.ID, r, single, replies[r.ID])
		}
		plan.Turns = append(plan.Turns, turn)
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		return ""
	}
	return string(raw)
}

func recoveryFilesBound(env conversation.Envelope, signed []agentcontract.Attachment) bool {
	req := env.Request
	if req.Validate() != nil || req.ChannelID != env.Channel || req.SourceID != env.Source || req.RootID != env.Root || req.AnchorID != env.Anchor || len(req.Files) != len(signed) {
		return false
	}
	for i, f := range req.Files {
		// A previously imported file can be listed in the assignment. Its
		// copy is never proof of a new upload by the triggering author.
		imported := f.Origin == "thread_history" && !slices.Contains(env.TriggerIDs, f.PostID)
		if f.FileID != signed[i].ID || f.Name != signed[i].Name || f.Origin != "thread" && !imported || f.ChannelID != env.Channel {
			return false
		}
	}
	return true
}

func validRecoveryPost(post mattermost.Post, key conversation.Key, author string) bool {
	return post.ChannelID == key.Channel && post.Root() == key.Root && post.UserID == author && post.DeleteAt == 0 && post.Type == "" && post.Props["from_webhook"] == nil && post.Props["attachments"] == nil
}

// Only reference an already published final answer. The receipt certifies
// delivery, never the success of business operations or access to their sources.
func recoveryResults(env conversation.Envelope, bot string, r conversation.Run, s conversation.Session, posts []mattermost.Post) []recoveryPost {
	if r.Status != "completed" || r.CancelRequested || r.AgentStatus != "completed" || r.FinalMessageID == "" || len(r.Deliveries) == 0 || delivery.Failure(r, env.Render) != "" {
		return nil
	}
	output, err := hookOutput(s, r, env, bot)
	if err != nil || len(output.Errors) != 0 {
		return nil
	}
	var answer string
	for _, m := range s.Messages {
		if m.ID == r.FinalMessageID {
			if answer != "" || m.Role != "assistant" || m.Kind != "answer" || m.Position < 0 || m.Text == "" {
				return nil
			}
			answer = m.Text
		}
	}
	if answer == "" {
		return nil
	}
	pub := delivery.Publisher{Key: env.Key(), BotID: bot, Posts: posts}
	var result []recoveryPost
	for _, post := range pub.ConfirmedAnswer(s.ID, r, answer, env.Render, output.Files) {
		if !validRecoveryPost(post, env.Key(), bot) {
			return nil
		}
		result = append(result, recoveryReference(post))
	}
	return result
}
