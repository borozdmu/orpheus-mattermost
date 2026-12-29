package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	api "github.com/orpheus-agents/orpheus/client"
	"github.com/orpheus-agents/orpheus/client/modelcommand"
)

type chatModels interface {
	ChatAdmin(context.Context, mattermost.Channel, mattermost.User) (bool, error)
	ModelSettings(context.Context, string, string) (map[string]mattermost.ModelSetting, error)
	SaveModelSetting(context.Context, string, string, string, mattermost.ModelSetting) error
}

// Each refusal belongs to a run request on this exact thread. The session
// may have advanced to a later run or lost its sandbox since the refusal.
func refusedModelInput(key conversation.Key, s conversation.Session, r api.ModelRefusal) (conversation.Envelope, bool) {
	var env conversation.Envelope
	if s.ExternalKey != key.External() || r.Revision == "" || !localArtifactPattern.MatchString(r.InputHash) ||
		len(r.Versions) == 0 || r.Versions[0].ID != r.Anchor || !slices.ContainsFunc(s.Runs, func(run conversation.Run) bool {
		return run.SessionID == s.ID && r.RequestKey.String() == key.Operation(r.Anchor, "run", s.ID, run.ID)
	}) {
		return env, false
	}
	env.Anchor, env.Revision = r.Anchor, r.Revision
	for _, v := range r.Versions {
		if !config.ValidID(v.ID) || v.EditAt < 0 || !localArtifactPattern.MatchString(v.Sha256) || slices.Contains(env.TriggerIDs, v.ID) {
			return conversation.Envelope{}, false
		}
		env.TriggerIDs = append(env.TriggerIDs, v.ID)
		env.Versions = append(env.Versions, conversation.Version{ID: v.ID, EditedAt: v.EditAt, Hash: v.Sha256})
	}
	return env, true
}

func refusalNotice(r api.ModelRefusal) string {
	if r.Reason == nil || *r.Reason == "" {
		return rejectionText("incompatible_model_profile")
	}
	switch *r.Reason {
	case "session_unavailable", "file_script_attempt_conflict":
		if config.SkillDigest(r.Revision) != "" {
			return rejectionText(*r.Reason)
		}
	}
	return ""
}

func (e *Engine) recoverModelRefusals(ctx context.Context, w config.Workflow, p *delivery.Publisher, snapshot conversation.Snapshot) (map[conversation.Version]bool, error) {
	var refused map[conversation.Version]bool
	var current map[conversation.Version]string
	var noticeErr error
	for _, s := range snapshot.Sessions {
		if s.ModelRefusals == nil || len(*s.ModelRefusals) == 0 {
			continue
		}
		if refused == nil {
			refused = make(map[conversation.Version]bool)
			current = make(map[conversation.Version]string)
			for _, post := range p.Posts {
				if post.ChannelID != p.Key.Channel || post.Root() != p.Key.Root || post.UserID == e.Bot.ID || post.DeleteAt != 0 ||
					post.CreateAt < w.AdmissionFrom().UnixMilli() || w.AdmissionCheckpoint != nil && !w.AdmissionCheckpoint.Allows(post.ID, post.CreateAt) {
					continue
				}
				current[conversation.PostVersion(post)] = post.UserID
			}
		}
		for _, record := range *s.ModelRefusals {
			env, valid := refusedModelInput(p.Key, s, record)
			if !valid {
				continue
			}
			var authors []string
			for _, v := range env.Versions {
				refused[v] = true
				if author := current[v]; author != "" {
					authors = append(authors, author)
				}
			}
			// Even when we cannot explain a final refusal, never replay its exact input.
			reason := refusalNotice(record)
			if reason == "" {
				continue
			}
			id := rejectionID(env.Anchor, env.Revision, reason, record.InputHash)
			if len(authors) == 0 || noticeErr != nil || p.CompleteNotice("input_rejected", id) {
				continue
			}
			// A receipt is not a grant. Only the original protected route
			// may publish this control notice to a confirmed audience.
			if !w.ParticipantRouting || w.Access == nil || !w.Access.VerifyAccountCards || w.Access.BotID != e.Bot.ID ||
				p.Key.Source != e.SourceID || p.Key.Workflow != w.ID {
				noticeErr = errors.New("protected model refusal binding mismatch")
				continue
			}
			audience, _, err := e.confirmAudience(ctx, w, p.Key)
			if err != nil {
				noticeErr = err
				continue
			}
			if slices.ContainsFunc(authors, func(id string) bool { return !slices.Contains(audience, id) || w.Access.ReceiveOnly(id) }) {
				continue
			}
			env.Render = conversation.NewRender(w)
			noticeErr = e.rejectWithHash(ctx, p, env, record.InputHash, reason)
		}
	}
	return refused, noticeErr
}

func modelArgs(p mattermost.Post, channel mattermost.Channel, bot mattermost.User) ([]string, bool) {
	if p.ChannelID != channel.ID || p.UserID == bot.ID || p.DeleteAt != 0 || p.Type != "" || p.Props["from_webhook"] != nil {
		return nil, false
	}
	fields := strings.Fields(p.Message)
	if len(fields) > 0 && strings.EqualFold(fields[0], "@"+bot.Username) {
		fields = fields[1:]
	} else if channel.Type != "D" {
		return nil, false
	}
	if len(fields) == 0 || fields[0] != "/model" {
		return nil, false
	}
	return fields[1:], true
}

func selectedChatModel(settings map[string]mattermost.ModelSetting, base string, before int64, anchor string) (string, bool) {
	latest := int64(0)
	latestID, profile := "", base
	for id, s := range settings {
		if s.Base != base || !modelcommand.InFamily(base, s.Profile) || s.At > before || (s.At == before && id >= anchor) {
			continue
		}
		if s.At > latest || (s.At == latest && id > latestID) {
			latest, latestID, profile = s.At, id, s.Profile
		}
	}
	return profile, latestID != ""
}

const unavailableSelection = "Не удалось подтвердить права участников. Настройка модели не изменена."

func (e *Engine) modelReply(ctx context.Context, store chatModels, w config.Workflow, channel mattermost.Channel, post mattermost.Post, args []string) (string, error) {
	user, err := e.MM.User(ctx, post.UserID)
	if w.ParticipantModels && err != nil {
		return unavailableSelection, nil //nolint:nilerr // Leave unconfirmed participant commands pending in groups.
	}
	if err != nil {
		return "", err
	}
	if w.ParticipantModels && participantGroup(w, channel) && (user.ID != post.UserID || user.IsBot || user.DeleteAt != 0) {
		return unavailableSelection, nil
	}
	if user.ID != post.UserID || user.IsBot || post.EditAt != 0 {
		return "Отправьте команду новым сообщением.", nil
	}
	admin := w.ParticipantModels
	if admin {
		if !w.ParticipantRouting || w.Access == nil || !w.Access.VerifyAccountCards || w.Access.ReceiveOnly(post.UserID) || user.DeleteAt != 0 || w.Draining {
			return unavailableSelection, nil
		}
		roster, _, checkErr := e.confirmAudience(ctx, w, conversation.Key{Source: e.SourceID, Workflow: w.ID, Channel: channel.ID, Root: post.Root()})
		if checkErr != nil || !slices.Contains(roster, post.UserID) {
			return unavailableSelection, nil //nolint:nilerr // Leave unconfirmed participant commands pending in groups.
		}
	} else {
		admin, err = store.ChatAdmin(ctx, channel, user)
	}
	if err != nil {
		return "", err
	}
	if !admin {
		return "Команда доступна администратору этого чата.", nil
	}
	settings, err := store.ModelSettings(ctx, e.Bot.ID, channel.ID)
	if err != nil {
		return "", err
	}
	if previous, ok := settings[post.ID]; ok {
		return previous.Reply, nil
	}
	catalog, ok := e.API.(interface {
		Profiles(context.Context) ([]api.Profile, error)
	})
	if !ok {
		return "", errors.New("model catalog unavailable")
	}
	items, err := catalog.Profiles(ctx)
	if err != nil {
		return "Не удалось получить каталог моделей. Повторите команду позже.", nil //nolint:nilerr // Report the catalog outage as a service reply.
	}
	current, _ := selectedChatModel(settings, w.Profile, post.CreateAt, post.ID)
	var profile, reply string
	if w.ParticipantModels {
		profile, reply = modelcommand.SelectGPT(items, w.Profile, current, args)
	} else {
		profile, reply = modelcommand.Select(items, w.Profile, current, args)
	}
	if profile != "" {
		err = store.SaveModelSetting(ctx, e.Bot.ID, channel.ID, post.ID, mattermost.ModelSetting{Profile: profile, Base: w.Profile, At: post.CreateAt, Reply: reply})
	}
	return reply, err
}

func (e *Engine) modelCommands(ctx context.Context, w config.Workflow, ch mattermost.Channel, p *delivery.Publisher, posts []mattermost.Post) ([]mattermost.Post, int, error) {
	waiting := 0
	handled := map[string]bool{}
	for _, post := range p.Posts {
		var id string
		if post.UserID == e.Bot.ID && post.ChannelID == ch.ID && post.Root() == p.Key.Root && post.DeleteAt == 0 && json.Unmarshal(post.Props["orpheus_model_command"], &id) == nil {
			handled[id] = true
		}
	}
	var commands []string
	for _, post := range posts {
		args, ok := modelArgs(post, ch, e.Bot)
		if !ok {
			continue
		}
		commands = append(commands, post.ID)
		if w.OrdinaryUse() || handled[post.ID] || post.CreateAt < w.AdmissionFrom().UnixMilli() {
			continue
		}
		store, ok := e.MM.(chatModels)
		if !ok {
			return nil, 0, errors.New("chat preferences unavailable")
		}
		trace := e.trace(p.Key, post.ID)
		reply, err := e.modelReply(trace.bind(ctx), store, w, ch, post, args)
		if err != nil {
			return nil, 0, err
		}
		// Do not post a public refusal or mark a recoverable command done.
		if w.ParticipantModels && participantGroup(w, ch) && reply == unavailableSelection {
			waiting++
			continue
		}
		created, err := e.MM.Create(ctx, mattermost.CreatePost{ChannelID: ch.ID, RootID: p.Key.Root, Message: reply, PendingID: "model-" + post.ID, Props: map[string]any{"orpheus_model_command": post.ID}})
		trace.delivered("model_command", created.ID, true, err)
		if err != nil {
			return nil, 0, err
		}
	}
	return slices.DeleteFunc(posts, func(post mattermost.Post) bool {
		return slices.Contains(commands, post.ID) || (post.UserID == e.Bot.ID && post.Props["orpheus_model_command"] != nil)
	}), waiting, nil
}
