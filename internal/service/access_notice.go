package service

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

type audienceDenial struct {
	code string
	ids  []string
}

func (d *audienceDenial) Error() string { return strings.ReplaceAll(d.code, "_", " ") }

var publicUsername = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
var errWithholdOutput = errors.New("original output authority cannot be confirmed")
var errNoticeChanged = errors.New("channel membership or admission decision changed before notice")

// denialText reads only verified channel members. Identifiers from the downstream service,
// email, profile text, and request or result content never enter the notice.
func denialText(d *audienceDenial, usernames map[string]string, service string) (string, error) {
	switch d.code {
	case "channel_policy_unavailable":
		return "Сейчас не удалось проверить права участников этого чата. Попробуйте отправить запрос позже.", nil
	case "service_access_denied", "input_subject_denied":
		if service == "" {
			service = "Сервис данных"
		}
		return service + " не подтвердил доступ для этого чата. Служба не указала, для какого участника. Попросите администратора проверить привязки и права, затем повторите запрос.", nil
	case "channel_policy_denied":
		return "Правила доступа этого чата не разрешают выполнить запрос. Проверьте права у администратора и повторите запрос.", nil
	case "identity_unmapped", "identity_unconfirmed", "participant_access_unconfirmed":
	default:
		return "", errors.New("unsupported admission notice")
	}
	names := make([]string, 0, len(d.ids))
	for _, id := range d.ids {
		name := "участник без доступного имени"
		if publicUsername.MatchString(usernames[id]) {
			name = "`" + usernames[id] + "`"
		}
		names = append(names, name)
	}
	if d.code == "participant_access_unconfirmed" {
		if service == "" {
			service = "Сервис данных"
		}
		return service + " не подтвердил доступ для следующих участников чата: " + strings.Join(names, ", ") + ". Попросите администратора проверить привязку учётной записи и доступ к этому агенту, затем повторите запрос.", nil
	}
	account := "учётной записью сервиса данных"
	if service != "" {
		account = "учётной записью " + service
	}
	start := "Не удалось подтвердить связь с " + account + " у следующих участников чата: "
	if d.code == "identity_unmapped" {
		start = "Для следующих участников чата не настроена связь с " + account + ": "
	}
	return start + strings.Join(names, ", ") + ". Попросите администратора проверить привязку учётных записей, затем отправьте запрос ещё раз.", nil
}

// A control notice is tied to the exact request and contains no agent output. Re-observe
// the channel and the decision immediately before each newly created post, including retries.
func (e *Engine) accessNotice(ctx context.Context, w config.Workflow, p *delivery.Publisher, env conversation.Envelope, actor string, authors []string, failure error, outputRun string) error {
	denied, ok := errors.AsType[*audienceDenial](failure)
	if !ok || w.OrdinaryUse() && denied.code != "channel_policy_denied" {
		return failure
	}
	request := e.trace(p.Key, env.TriggerIDs...)
	request.run = outputRun
	switch denied.code {
	case "identity_unmapped", "identity_unconfirmed", "participant_access_unconfirmed", "channel_policy_denied":
		request.log("route", "denied", denied.code)
	case "channel_policy_unavailable":
		request.log("route", "failed", "channel_policy_unavailable")
	}
	ctx = request.bind(ctx)
	if !e.noticeDue(w, p, env) {
		request.log("delivery", "skipped", "notice_not_due")
		return nil
	}
	waiting := denied.code == "service_credentials_unavailable"
	observe := func(ctx context.Context) ([]string, string, error) {
		// This is an explanation in the original direct conversation only.
		// Verify the signed recipient and current grant again before Create.
		if outputRun == "" && w.ParticipantRouting && w.AgentID == "mark" && env.Report == nil &&
			(waiting || denied.code == "service_access_denied" || denied.code == "input_subject_denied") {
			a, err := e.signedThreadInput(w, p.Key, env)
			if err != nil || !w.DirectMessages || a.Audience.ChannelType != "D" || len(a.Readers) != 1 ||
				a.Readers[0] != a.Author || a.Author.ID != actor || len(authors) != 1 || authors[0] != actor ||
				e.confirmCorporate(ctx, a) != nil {
				return nil, "", errNoticeChanged
			}
			post, err := e.MM.Post(ctx, env.Anchor)
			if err != nil || post.UserID != actor || post.ChannelID != p.Key.Channel || post.Root() != p.Key.Root ||
				post.DeleteAt != 0 || !slices.Contains(env.Versions, conversation.PostVersion(post)) {
				return nil, "", errNoticeChanged
			}
			text := directRefusalText
			if waiting {
				text = "Временный сбой. Повторять вопрос пока не нужно."
			}
			return []string{actor}, text, nil
		}
		usernames := make(map[string]string, len(denied.ids))
		for _, id := range denied.ids {
			usernames[id] = ""
		}
		aud, _, err := e.readAudience(ctx, w, p.Key, usernames)
		if err != nil {
			return nil, "", err
		}
		for _, who := range authors {
			if !slices.Contains(aud, who) || who == e.Bot.ID || w.Access.ReceiveOnly(who) {
				return nil, "", errNoticeChanged
			}
		}
		_, _, decision := projectAccess(*w.Access, aud, actor)
		if decision == nil && w.Access.LocalPolicy() {
			decision = e.workflowGate(ctx, w, env, aud, authors)
		}
		// A definitive core refusal has no person-level details. Checking it by
		// submitting the request again could start a run, so only recheck the local audience.
		if decision == nil && (denied.code == "service_access_denied" || denied.code == "input_subject_denied") {
			decision = denied
		}
		now, ok := errors.AsType[*audienceDenial](decision)
		if !ok || denied.code != now.code || !slices.Equal(denied.ids, now.ids) {
			return nil, "", errNoticeChanged
		}
		text, err := denialText(now, usernames, e.Config.AccessNoticeService)
		return aud, text, err
	}
	aud, text, err := observe(ctx)
	if err != nil {
		return err
	}
	safe := *p
	safe.Observe = request.observe
	if outputRun == "" && w.ParticipantRouting && w.AgentID == "mark" &&
		(denied.code == "service_access_denied" || denied.code == "input_subject_denied") {
		safe.Observe = func(r delivery.Receipt, reply string, attempted bool, err error) {
			request.observe(r, reply, attempted, err)
			status := mattermost.Status(err)
			if attempted && err != nil && (status == 0 || status == 408 || status >= 500) {
				// A missing response does not prove that the notice failed.
				e.clear(p.Key)
			}
		}
	}
	safe.BeforeCreate = func(ctx context.Context) error {
		current, msg, err := observe(ctx)
		if err != nil {
			return err
		}
		if !slices.Equal(aud, current) || msg != text {
			return errNoticeChanged
		}
		return nil
	}
	kind := "input_unmapped"
	run := env.Anchor
	if outputRun != "" {
		kind = "output_access_notice"
		run = outputRun
	}
	// Multiple fragments share one receipt group. Only the final fragment marks the
	// input rejected, so a failure between fragments can resume after a restart.
	group := run
	if waiting {
		kind = "input_waiting"
		group += ":" + attachments.Hash([]byte(noticeVersions(env)))
	} else if kind == "input_unmapped" {
		group += ":" + attachments.Hash([]byte(env.Revision+"\n"+strings.Join(env.TriggerIDs, "\n")+"\n"+text+"\n"+noticeVersions(env)))
	}
	for _, part := range delivery.Parts(p.Key, "", group, kind, text, env.Render, nil) {
		part.Receipt.Temporary = waiting
		if kind == "input_unmapped" && part.Receipt.Part == part.Receipt.Parts-1 {
			part.Receipt.TriggerIDs = env.TriggerIDs
			for _, v := range env.Versions {
				if slices.Contains(env.TriggerIDs, v.ID) {
					part.Receipt.InputVersions = append(part.Receipt.InputVersions, v)
				}
			}
		}
		if waiting {
			// A waiting notice must never veto the question. Record only its send attempt.
			seen, err := e.MM.AccessRefusals(ctx, e.Bot.ID, p.Key.External())
			if err != nil {
				return err
			}
			ready := attachments.ObjectHash([]any{"mark:waiting", group, part.Receipt.Part})
			if err := e.publishDirectNotice(ctx, &safe, part, ready, seen); err != nil {
				return err
			}
			continue
		}
		if err := safe.Publish(ctx, part); err != nil {
			return err
		}
	}
	p.Posts = safe.Posts
	return nil
}

func noticeVersions(env conversation.Envelope) string {
	versions := slices.DeleteFunc(slices.Clone(env.Versions), func(v conversation.Version) bool { return !slices.Contains(env.TriggerIDs, v.ID) })
	b, _ := json.Marshal(versions)
	return string(b)
}

func triggerAuthors(p pending) (string, []string) {
	var actor string
	var authors []string
	for _, post := range p.TriggerPosts {
		if post.ID == p.Envelope.Anchor {
			actor = post.UserID
		}
		if !slices.Contains(authors, post.UserID) {
			authors = append(authors, post.UserID)
		}
	}
	return actor, authors
}

func (e *Engine) noticeStart(w config.Workflow) time.Time {
	if !e.Config.AccessNoticesFrom.IsZero() {
		return e.Config.AccessNoticesFrom
	}
	return w.Since
}
func (e *Engine) noticeDue(w config.Workflow, p *delivery.Publisher, env conversation.Envelope) bool {
	return slices.ContainsFunc(p.Posts, func(post mattermost.Post) bool {
		return post.ChannelID == p.Key.Channel && post.Root() == p.Key.Root && post.DeleteAt == 0 && slices.Contains(env.TriggerIDs, post.ID) && !time.UnixMilli(post.CreateAt).Before(e.noticeStart(w))
	})
}

func (e *Engine) inputAccessNotice(ctx context.Context, key conversation.Key, p pending, code string) error {
	publisher := &delivery.Publisher{MM: e.MM, Key: key, BotID: e.Bot.ID}
	if err := publisher.Refresh(ctx); err != nil {
		return err
	}
	// A re-read can find a new version while an earlier refusal is pending.
	if p.accessRefused && p.Channel.Type == "D" && p.Workflow.AgentID == "mark" && p.Workflow.ParticipantRouting &&
		slices.ContainsFunc(publisher.Posts, func(post mattermost.Post) bool {
			return post.ID == p.Envelope.Anchor && (post.DeleteAt != 0 || !slices.Contains(p.Envelope.Versions, conversation.PostVersion(post)))
		}) {
		e.clear(key)
		return nil
	}
	if p.accessRefused && p.Channel.Type == "D" && p.Workflow.ParticipantRouting && p.Workflow.AgentID == "mark" {
		return e.stageDirectRefusal(ctx, publisher, p)
	}
	actor, authors := triggerAuthors(p)
	if err := e.accessNotice(ctx, p.Workflow, publisher, p.Envelope, actor, authors, &audienceDenial{code: code}, ""); err != nil {
		return err
	}
	if code != "service_credentials_unavailable" {
		e.clear(key)
	}
	return nil
}

const directRefusalText = "Для этого запроса нет доступа. Обратитесь к администратору."

func noticeReady(version string) string {
	return attachments.ObjectHash([]string{"mark:refusal:ready", version})
}

// Persist the veto and one pending explanation for the whole refused batch in
// one private preference. Only the exact anchor can resume the explanation.
func (e *Engine) stageDirectRefusal(ctx context.Context, pub *delivery.Publisher, p pending) error {
	key, env := pub.Key, p.Envelope
	actor, authors := triggerAuthors(p)
	a, err := e.signedThreadInput(p.Workflow, key, env)
	if err != nil || !p.Workflow.DirectMessages || a.Audience.ChannelType != "D" ||
		len(a.Readers) != 1 || a.Readers[0] != a.Author || a.Author.ID != actor || len(authors) != 1 {
		return errNoticeChanged
	}
	i := slices.IndexFunc(p.TriggerPosts, func(post mattermost.Post) bool { return post.ID == env.Anchor })
	if i < 0 {
		return errNoticeChanged
	}
	post := p.TriggerPosts[i]
	ready := noticeReady(waitingVersion(key, post))
	binding := attachments.ObjectHash([]any{ready, a.Author, a.Audience, a.Confirmation.Revision})
	if err = e.saveDeniedInput(ctx, key, p, ready, binding); err != nil {
		return err
	}
	e.clear(key)
	seen, err := e.MM.AccessRefusals(ctx, e.Bot.ID, key.External())
	if err != nil {
		return err
	}
	return e.directRefusal(ctx, p.Workflow, pub, post, seen)
}

// The exact signed recipient must still be the sole human in this DM.
// Recheck the account and version without reopening the original admission.
func (e *Engine) checkDirectRefusal(ctx context.Context, key conversation.Key, post mattermost.Post, seen map[string]bool) error {
	route, err := e.corporateRoute(key.Channel, "D")
	if err != nil || route.Draining || route.ID != key.Workflow || route.AgentID != "mark" ||
		!route.DirectMessages || !route.ParticipantRouting || route.Access == nil || !route.Access.VerifyAccountCards ||
		route.Mattermost.Source(e.Bot.ID) != key.Source || key.Source != e.SourceID {
		return errNoticeChanged
	}
	roster, _, err := e.confirmInputAudience(ctx, *route, key, post.ID)
	if err != nil {
		return err
	}
	readers, err := corporateReaders(*route, roster)
	if err != nil || len(readers) != 1 || readers[0].ID != post.UserID || readers[0].BotID != "" {
		return errNoticeChanged
	}
	version := waitingVersion(key, post)
	audience, err := e.describeAudience(ctx, *route, key, roster)
	binding := attachments.ObjectHash([]any{noticeReady(version), readers[0], audience, audienceRevision(*route, roster)})
	if err != nil || audience.ChannelType != "D" || !seen[binding] {
		return errNoticeChanged
	}
	fresh, err := e.MM.Post(ctx, post.ID)
	if err != nil {
		return err
	}
	if fresh.ChannelID != key.Channel || fresh.Root() != key.Root || fresh.DeleteAt != 0 || waitingVersion(key, fresh) != version {
		return errNoticeChanged
	}
	return nil
}

func (e *Engine) directRefusal(ctx context.Context, w config.Workflow, pub *delivery.Publisher, post mattermost.Post, seen map[string]bool) error {
	key := pub.Key
	version := waitingVersion(key, post)
	ready := noticeReady(version)
	if !seen[version] || !seen[ready] || post.DeleteAt != 0 || time.UnixMilli(post.CreateAt).Before(e.noticeStart(w)) {
		return errNoticeChanged
	}
	trace := e.trace(key, post.ID)
	safe := delivery.Publisher{MM: e.MM, Key: key, BotID: e.Bot.ID, Posts: pub.Posts, Observe: trace.observe}
	// The fixed text fits the minimum supported post size (64 characters).
	parts := delivery.Parts(key, "", post.ID+":"+ready, "input_unmapped", directRefusalText, conversation.NewRender(w), nil)
	if len(parts) != 1 {
		return delivery.ErrBinding
	}
	part := parts[0]
	part.Receipt.TriggerIDs = []string{post.ID}
	part.Receipt.InputVersions = []conversation.Version{conversation.PostVersion(post)}
	safe.BeforeCreate = func(ctx context.Context) error {
		return e.checkDirectRefusal(ctx, key, post, seen)
	}
	return e.publishDirectNotice(ctx, &safe, part, ready, seen)
}

func (e *Engine) publishDirectNotice(ctx context.Context, safe *delivery.Publisher, part delivery.Part, ready string, seen map[string]bool) error {
	key, check := safe.Key, safe.BeforeCreate
	defer func() { safe.BeforeCreate = check }()
	// A definitive HTTP 429 is the only result that reopens an attempt.
	attempt := attachments.Hash([]byte("sending:" + ready))
	retry := attachments.Hash([]byte("429:" + attempt))
	for seen[attempt] && seen[retry] {
		attempt = attachments.Hash([]byte("sending:" + retry))
		retry = attachments.Hash([]byte("429:" + attempt))
	}
	started := false
	safe.BeforeCreate = func(ctx context.Context) error {
		// Publish checks native receipts first. A missing post never clears an attempt.
		if seen[attempt] {
			return delivery.ErrUnconfirmed
		}
		if err := check(ctx); err != nil {
			return err
		}
		if err := e.saveRefusal(ctx, key, []string{attempt}); err != nil {
			return err
		}
		started = true
		return nil
	}
	err := safe.Publish(ctx, part)
	if started && mattermost.Status(err) == 429 {
		if saveErr := e.saveRefusal(ctx, key, []string{retry}); saveErr != nil {
			return saveErr
		}
	}
	return err
}
