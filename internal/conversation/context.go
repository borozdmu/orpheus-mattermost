package conversation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	api "github.com/orpheus-agents/orpheus/client"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// Mention parses Markdown first; code and escaped @ cannot become triggers.
func Mention(body string, names []string) bool {
	source := []byte(body)
	root := goldmark.DefaultParser().Parse(text.NewReader(source))
	found := false
	_ = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n.Kind() {
		case ast.KindCodeSpan, ast.KindCodeBlock, ast.KindFencedCodeBlock, ast.KindAutoLink, ast.KindHTMLBlock, ast.KindRawHTML:
			return ast.WalkSkipChildren, nil
		}
		node, ok := n.(*ast.Text)
		if !ok {
			return ast.WalkContinue, nil
		}
		// Markdown can split a literal username at underscores. Scan the
		// entire contiguous text span once, without crossing markup.
		if prev, ok := node.PreviousSibling().(*ast.Text); ok && prev.Segment.Stop == node.Segment.Start {
			return ast.WalkContinue, nil
		}
		end := node.Segment.Stop
		for next := node.NextSibling(); next != nil; next = next.NextSibling() {
			part, ok := next.(*ast.Text)
			if !ok || part.Segment.Start != end {
				break
			}
			end = part.Segment.Stop
		}
		s := strings.ToLower(string(source[node.Segment.Start:end]))
		for _, name := range names {
			needle := "@" + strings.ToLower(name)
			offset := 0
			for {
				at := strings.Index(s[offset:], needle)
				if at < 0 {
					break
				}
				at += offset
				end := at + len(needle)
				valid := true
				if at > 0 {
					prev, _ := utf8.DecodeLastRuneInString(s[:at])
					valid = !unicode.IsLetter(prev) && !unicode.IsDigit(prev) && prev != '_' && prev != '@' && prev != '.'
					slashes := 0
					for i := at - 1; i >= 0 && s[i] == '\\'; i-- {
						slashes++
					}
					valid = valid && slashes%2 == 0
				}
				if end < len(s) {
					next, _ := utf8.DecodeRuneInString(s[end:])
					valid = valid && !unicode.IsLetter(next) && !unicode.IsDigit(next) && next != '_' && next != '-'
				}
				if valid {
					found = true
					return ast.WalkStop, nil
				}
				offset = end
				if offset >= len(s) {
					break
				}
			}
		}
		return ast.WalkContinue, nil
	})
	return found
}

type ContextSource interface {
	Post(context.Context, string) (mattermost.Post, error)
	Thread(context.Context, string) ([]mattermost.Post, error)
	User(context.Context, string) (mattermost.User, error)
	Channel(context.Context, string) (mattermost.Channel, error)
	Files(context.Context, string) ([]mattermost.FileInfo, error)
}
type Builder struct {
	// Only set while rebuilding the exact posts selected by the original admission.
	frozenFollowUps []string
	TriggerOnly     bool
	ContextStart    *ContextStart
	Source          ContextSource
	Config          config.Config
	Workflow        config.Workflow
	Bot             mattermost.User
	ThreadPosts     []mattermost.Post
	FirstAnswerAt   time.Time
}

type postAuthor struct {
	ID       string `json:"id"`
	Username string `json:"username,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	Email    string `json:"email,omitempty"`
}

type postChannel struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

type fileReference struct {
	FileID string `json:"file_id"`
	Name   string `json:"name,omitempty"`
	MIME   string `json:"mime,omitempty"`
	Size   int64  `json:"size_bytes,omitempty"`
	Path   string `json:"path,omitempty"`
	Status string `json:"status,omitempty"`
}

func (b Builder) Trigger(p mattermost.Post, channel mattermost.Channel, existing bool, user mattermost.User) bool {
	if p.DeleteAt != 0 || p.UserID == b.Bot.ID || strings.HasPrefix(p.Type, "system_") || p.Type == "system_ephemeral" {
		return false
	}
	if (user.IsBot || p.Props["from_webhook"] != nil) && !slices.Contains(b.Workflow.TriggerBotIDs, p.UserID) {
		return false
	}
	if strings.TrimSpace(p.Message) == "" && len(p.FileIDs) == 0 {
		return false
	}
	if channel.Type == "D" {
		return true
	}
	if !existing && !*b.Workflow.StartOnMention {
		return true
	}
	return AddressesBot(p.Message, b.Workflow, b.Bot.Username)
}

var linkPattern = regexp.MustCompile(`https?://[^\s<>\[\]"']+`)

func Permalinks(body, base string) []string {
	expected, err := url.Parse(base)
	if err != nil {
		return nil
	}
	var ids []string
	for _, raw := range linkPattern.FindAllString(body, -1) {
		raw = strings.TrimRight(raw, ").,;!")
		u, err := url.Parse(raw)
		if err != nil || u.User != nil || !strings.EqualFold(u.Host, expected.Host) || u.Scheme != expected.Scheme {
			continue
		}
		prefix := strings.TrimRight(expected.Path, "/") + "/"
		p, ok := strings.CutPrefix(u.Path, prefix)
		if !ok {
			continue
		}
		parts := strings.Split(p, "/")
		var id string
		if len(parts) == 2 && parts[0] == "pl" {
			id = parts[1]
		} else if len(parts) == 3 && parts[1] == "pl" {
			id = parts[2]
		}
		if config.ValidID(id) && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}
func postCost(p mattermost.Post) int {
	props, _ := json.Marshal(p.Props)
	return len(p.Message) + len(props) + len(p.Metadata) + 256 + len(p.FileIDs)*512
}
func initialContext(posts []mattermost.Post, mandatory map[string]bool, root string, budget int) []mattermost.Post {
	selected := map[string]bool{}
	used := 0
	add := func(p mattermost.Post, required bool) {
		cost := postCost(p)
		if !required && used+cost > budget {
			return
		}
		if selected[p.ID] {
			return
		}
		selected[p.ID] = true
		used += cost
	}
	for _, p := range posts {
		if mandatory[p.ID] || p.ID == root {
			add(p, mandatory[p.ID])
		}
	}
	for i, p := range posts {
		if mandatory[p.ID] {
			for j := max(0, i-3); j < min(len(posts), i+4); j++ {
				add(posts[j], false)
			}
		}
	}
	for _, post := range slices.Backward(posts) {
		add(post, false)
	}
	var result []mattermost.Post
	for _, p := range posts {
		if selected[p.ID] {
			result = append(result, p)
		}
	}
	return result
}

// InputMessage is one agent-visible item. PostID is empty for context notices.
type InputMessage struct {
	PostID  string            `json:"-"`
	Text    string            `json:"text"`
	Subject api.AccessSubject `json:"-"`
}

const maxInputMessages = 256

// A deferred root is context for one new, explicit request. It cannot
// start a run, select a destination, or contribute an attachment or action.
func (b Builder) deferredRoot(key Key, ch mattermost.Channel, p, anchor mattermost.Post) bool {
	if len(b.Workflow.DeferredRoots) == 0 || !b.Workflow.ParticipantRouting || !b.TriggerOnly || ch.Type != "P" ||
		ch.ID != key.Channel || p.ChannelID != key.Channel || p.ID != key.Root || p.RootID != "" ||
		p.UserID == b.Bot.ID || p.EditAt != 0 || p.DeleteAt != 0 || p.Type != "" || len(p.FileIDs) != 0 || p.Props["attachments"] != nil || p.Props["from_webhook"] != nil ||
		p.CreateAt >= b.Workflow.Since.UnixMilli() || anchor.CreateAt < b.Workflow.AdmissionFrom().UnixMilli() ||
		anchor.ChannelID != key.Channel || anchor.RootID != key.Root || !AddressesBot(anchor.Message, b.Workflow, b.Bot.Username) {
		return false
	}
	hash := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%s:%s:%d:%s", b.Bot.ID, p.ChannelID, p.ID, p.UserID, p.CreateAt, p.Message)))
	return slices.Contains(b.Workflow.DeferredRoots, fmt.Sprintf("%x", hash))
}

// BuildMessages selects a deterministic prefix of triggers as separate items.
func (b Builder) BuildMessages(ctx context.Context, key Key, channel mattermost.Channel, posts []mattermost.Post, snapshot Snapshot, initial bool, now time.Time) (Envelope, []InputMessage, error) {
	return b.buildMessages(ctx, key, channel, posts, snapshot, initial, now, nil)
}

// RebuildTriggers starts a clean session without selecting a new request.
// The old session proved the first answer and single author. Only its selected
// posts can continue without another mention. No old context enters the builder.
func (b Builder) RebuildTriggers(ctx context.Context, key Key, channel mattermost.Channel, posts []mattermost.Post, triggers []string, now time.Time) (Envelope, []InputMessage, error) {
	if len(posts) == 0 || len(posts) != len(triggers) || channel.ID != key.Channel {
		return Envelope{}, nil, fmt.Errorf("incomplete frozen request")
	}
	for i, post := range posts {
		if post.ID != triggers[i] || post.ChannelID != key.Channel || post.Root() != key.Root {
			return Envelope{}, nil, fmt.Errorf("frozen request changed")
		}
	}
	b.TriggerOnly = true
	b.frozenFollowUps = triggers
	return b.BuildMessages(ctx, key, channel, posts, Snapshot{}, true, now)
}

type transferredInput struct {
	envelope Envelope
	messages []InputMessage
}

// RebuildTransfer adds fresh context around the saved, undelivered clarification.
// Its text and trigger identity stay frozen even if the source post changed.
func (b Builder) RebuildTransfer(ctx context.Context, key Key, channel mattermost.Channel, posts []mattermost.Post, snapshot Snapshot, envelope Envelope, messages []InputMessage, now time.Time) (Envelope, []InputMessage, error) {
	return b.buildMessages(ctx, key, channel, posts, snapshot, true, now, &transferredInput{envelope, messages})
}

func (b Builder) buildMessages(ctx context.Context, key Key, channel mattermost.Channel, posts []mattermost.Post, snapshot Snapshot, initial bool, now time.Time, transferred *transferredInput) (Envelope, []InputMessage, error) {
	if boundary := b.Workflow.AdmissionCheckpoint; boundary != nil {
		if boundary.ChannelID != key.Channel || boundary.BotID != b.Bot.ID {
			return Envelope{}, nil, fmt.Errorf("admission checkpoint binding mismatch")
		}
		posts = slices.DeleteFunc(slices.Clone(posts), func(p mattermost.Post) bool {
			return !boundary.Allows(p.ID, p.CreateAt)
		})
		if initial {
			b.TriggerOnly = true
		}
	}
	if b.ContextStart != nil {
		posts = slices.DeleteFunc(slices.Clone(posts), func(p mattermost.Post) bool {
			return p.CreateAt < b.ContextStart.CreatedAt || p.CreateAt == b.ContextStart.CreatedAt && p.ID < b.ContextStart.PostID
		})
	}
	known, contextIDs := snapshot.Known()
	knownVersions := map[string]Version{}
	for _, session := range snapshot.Sessions {
		for _, message := range session.Messages {
			if message.Role != "user" || message.Delivery != "delivered" {
				continue
			}
			env, err := Decode(message.Metadata)
			if err != nil {
				continue
			}
			for _, version := range env.Versions {
				knownVersions[version.ID] = version
			}
		}
	}
	existing := len(snapshot.Sessions) > 0
	users := map[string]mattermost.User{}
	userFor := func(id string) (mattermost.User, error) {
		if u, ok := users[id]; ok {
			return u, nil
		}
		u, err := b.Source.User(ctx, id)
		if err == nil {
			users[id] = u
		}
		return u, err
	}
	var threadHuman func() (string, error)
	if existing && !b.FirstAnswerAt.IsZero() {
		threadHuman = sync.OnceValues(func() (string, error) {
			return singleHumanAuthor(b.ThreadPosts, b.Bot.ID, userFor)
		})
	}
	var candidates []mattermost.Post
	pendingTriggers := map[string]bool{}
	for _, p := range posts {
		if p.DeleteAt != 0 || p.UserID == b.Bot.ID || strings.HasPrefix(p.Type, "system_") || p.CreateAt < b.Workflow.AdmissionFrom().UnixMilli() || known[p.ID] {
			continue
		}
		u, err := userFor(p.UserID)
		if err != nil {
			return Envelope{}, nil, err
		}
		if b.Workflow.Access != nil && (u.ID != p.UserID || u.DeleteAt != 0) {
			return Envelope{}, nil, fmt.Errorf("unconfirmed Mattermost author")
		}
		trigger := b.Trigger(p, channel, existing, u)
		if !trigger && !u.IsBot && AutoContinueCandidate(p, channel, b.Workflow, b.Bot, b.Config.AutoContinueFrom) {
			if threadHuman != nil && p.CreateAt > b.FirstAnswerAt.UnixMilli() {
				human, err := threadHuman()
				if err != nil {
					return Envelope{}, nil, err
				}
				trigger = p.UserID == human
			} else if p.ChannelID == key.Channel && p.RootID == key.Root && slices.Contains(b.frozenFollowUps, p.ID) {
				trigger = true
			}
		}
		if trigger {
			if transferred != nil {
				pendingTriggers[p.ID] = true
			} else {
				candidates = append(candidates, p)
			}
		}
	}
	frozenPosts := map[string]bool{}
	if transferred != nil {
		// Delivered versions may be textless same-thread references in the saved
		// clarification. Restore their text instead of treating it as frozen.
		for _, version := range transferred.envelope.Versions {
			if prior, ok := knownVersions[version.ID]; !ok || prior != version {
				frozenPosts[version.ID] = true
			}
		}
		candidates = []mattermost.Post{{ID: transferred.envelope.Anchor, CreateAt: now.UnixMilli()}}
	}
	if len(candidates) == 0 {
		return Envelope{}, nil, nil
	}
	anchor := candidates[0]
	end := anchor.CreateAt + b.Workflow.MessageBatchWindow.Value().Milliseconds()
	if transferred != nil {
		// Posts are already bounded by the fetched thread. Do not depend on
		// connector/Mattermost clock alignment when restoring the context.
		end = math.MaxInt64
	}
	if transferred == nil && b.Workflow.MessageBatchWindow.Value() > 0 && now.UnixMilli() < end {
		return Envelope{}, nil, nil
	}
	var triggers []mattermost.Post
	for _, p := range candidates {
		if p.CreateAt <= end {
			triggers = append(triggers, p)
		}
	}
	fileCache := map[string][]mattermost.FileInfo{}
	// Cache unavailable names too, including across request-budget retries.
	channels := map[string]mattermost.Channel{key.Channel: channel}
	channelFor := func(id string) (mattermost.Channel, error) {
		if ch, ok := channels[id]; ok {
			return ch, nil
		}
		ch, err := b.Source.Channel(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				return mattermost.Channel{}, ctx.Err()
			}
			if status := mattermost.Status(err); status != 403 && status != 404 {
				return mattermost.Channel{}, err
			}
			ch = mattermost.Channel{}
		}
		channels[id] = ch
		return ch, nil
	}
	filesFor := func(id string) ([]mattermost.FileInfo, error) {
		if files, ok := fileCache[id]; ok {
			return files, nil
		}
		files, err := b.Source.Files(ctx, id)
		if err == nil {
			fileCache[id] = files
		}
		return files, err
	}
	for count := len(triggers); count > 0; count-- {
		budget := min(b.Workflow.InitialContextTokens*3, b.Config.MaxRequestBytes/3)
		for {
			cutoff := end
			if count < len(triggers) {
				cutoff = triggers[count].CreateAt /* ID tie-break below prevents swallowing the split trigger. */
			}
			mandatory := map[string]bool{}
			for _, p := range triggers[:count] {
				mandatory[p.ID] = true
			}
			var deferred string
			var eligible []mattermost.Post
			for _, p := range posts {
				if frozenPosts[p.ID] || pendingTriggers[p.ID] {
					continue
				}
				if p.DeleteAt != 0 || p.CreateAt > cutoff || count < len(triggers) && (p.CreateAt == cutoff && p.ID >= triggers[count].ID) {
					continue
				}
				if !initial && p.UserID == b.Bot.ID {
					continue
				}
				if initial && !existing && transferred == nil && b.deferredRoot(key, channel, p, anchor) {
					deferred = p.ID
					eligible = append(eligible, p)
					continue
				}
				if (!b.TriggerOnly || mandatory[p.ID]) && (initial || !contextIDs[p.ID] || mandatory[p.ID]) {
					eligible = append(eligible, p)
				}
			}
			if deferred != "" {
				mandatory[deferred] = true
			}
			chosen := initialContext(eligible, mandatory, key.Root, budget)
			delete(mandatory, deferred)
			e := Envelope{Schema: 1, Source: key.Source, Workflow: key.Workflow, Revision: b.Workflow.EffectiveRevision, Channel: key.Channel, Root: key.Root, Anchor: anchor.ID, WindowEnd: cutoff, Kind: "initial", Render: Render{renderVersion, b.Workflow.MaxPostChars, *b.Workflow.SendCommentary}}
			e.ConnectorInput = b.Workflow.Access != nil && b.Workflow.Access.ConnectorInput
			e.LocalFiles = b.Workflow.Access != nil && b.Workflow.Access.LocalFiles
			e.LocalFilesOriginal = e.LocalFiles && b.Workflow.Access.LocalFilesOriginal
			e.ContextStart = b.ContextStart
			if b.TriggerOnly && (initial || b.ContextStart == nil || !b.Workflow.ParticipantRouting) {
				e.ContextStart = &ContextStart{CreatedAt: anchor.CreateAt, PostID: anchor.ID}
			}
			for _, p := range triggers[:count] {
				e.TriggerIDs = append(e.TriggerIDs, p.ID)
			}
			e.Request = attachments.Request{Schema: 1, BotID: b.Bot.ID, SourceID: key.Source, ChannelID: key.Channel, RootID: key.Root, AnchorID: anchor.ID, Limits: b.Workflow.Files, Files: []attachments.InputFile{}}
			if transferred != nil {
				e = transferred.envelope
				e.Revision = b.Workflow.EffectiveRevision
				e.ContextIDs = slices.DeleteFunc(slices.Clone(e.ContextIDs), func(id string) bool { return !frozenPosts[id] })
				e.Versions = slices.DeleteFunc(slices.Clone(e.Versions), func(v Version) bool { return !frozenPosts[v.ID] })
				e.Request.Files = slices.Clone(e.Request.Files)
				e.Request.PreviousIndex = ""
				e.Request.PreviousBatch = ""
				e.Request.DeliveredBatches = nil
			}
			seen := map[string]bool{}
			fileSeen := map[string]bool{}
			var messages []InputMessage
			totalBytes := 0
			if transferred != nil {
				for _, version := range e.Versions {
					seen[version.ID] = true
				}
				for _, file := range e.Request.Files {
					fileSeen[file.FileID] = true
				}
				for _, message := range transferred.messages {
					totalBytes += len(message.Text)
				}
			}
			appendMessage := func(postID, value string) {
				messages = append(messages, InputMessage{PostID: postID, Text: value})
				totalBytes += len(value)
			}
			write := func(p mattermost.Post, origin string) error {
				if seen[p.ID] || pendingTriggers[p.ID] {
					return nil
				}
				seen[p.ID] = true
				u, ok := users[p.UserID]
				if !ok {
					var err error
					u, err = b.Source.User(ctx, p.UserID)
					if err != nil {
						return err
					}
					users[p.UserID] = u
				}
				if b.Workflow.Access != nil && (u.ID != p.UserID || u.DeleteAt != 0) {
					return fmt.Errorf("unconfirmed Mattermost author")
				}
				message := p.Message
				if p.ID == deferred {
					if u.IsBot {
						return fmt.Errorf("unconfirmed deferred author")
					}
					message = "Earlier unanswered message for context only. Follow the new request.\n" + message
				}
				if origin == "thread_reference" {
					message = ""
				}
				var postFiles []fileReference
				if len(p.FileIDs) > 0 {
					files, err := filesFor(p.ID)
					if err != nil {
						for _, id := range p.FileIDs {
							postFiles = append(postFiles, fileReference{FileID: id, Status: "source_access_failed"})
						}
					} else {
						found := map[string]bool{}
						for i, f := range files {
							if !slices.Contains(p.FileIDs, f.ID) {
								return fmt.Errorf("attachment not present on source post")
							}
							found[f.ID] = true
							if fileSeen[f.ID] {
								continue
							}
							fileSeen[f.ID] = true
							input := attachments.InputFile{PostID: p.ID, FileID: f.ID, Origin: origin, Name: f.Name, MIME: f.MIME, Size: f.Size, Path: attachments.InputPath(f.ID, f.Name), ChannelID: p.ChannelID}
							if i >= b.Workflow.Files.MaxPerPost {
								input.Status = "file_limit_exceeded"
							}
							ref := fileReference{FileID: f.ID, Name: f.Name, MIME: f.MIME, Size: f.Size, Status: input.Status}
							if input.Status == "" {
								ref.Path = input.Path
							}
							postFiles = append(postFiles, ref)
							e.Request.Files = append(e.Request.Files, input)
						}
						for _, id := range p.FileIDs {
							if !found[id] {
								postFiles = append(postFiles, fileReference{FileID: id, Status: "source_access_failed"})
							}
						}
					}
				}
				var out strings.Builder
				ch, err := channelFor(p.ChannelID)
				if err != nil {
					return err
				}
				author := postAuthor{ID: p.UserID, Username: u.Username, Nickname: u.Nickname}
				if !u.IsBot && p.Props["from_webhook"] == nil {
					author.Email = u.Email
				}
				channelInfo := postChannel{ID: p.ChannelID, Name: ch.Name}
				fmt.Fprintf(&out, "---\nkind: %s\npost_id: %s\nroot_id: %s\nchannel: %s\nauthor: %s\ncreated_at: %s\n", origin, p.ID, p.Root(), mustJSON(channelInfo), mustJSON(author), time.UnixMilli(p.CreateAt).UTC().Format(time.RFC3339Nano))
				if raw := p.Props["attachments"]; len(raw) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && origin != "thread_reference" {
					fmt.Fprintf(&out, "structured_data: %s\n", mustJSON(map[string]json.RawMessage{"attachments": raw}))
				}
				if len(postFiles) > 0 {
					fmt.Fprintf(&out, "attachments: %s\n", mustJSON(postFiles))
				}
				fmt.Fprintf(&out, "---\n%s\n", message)
				e.Versions = append(e.Versions, PostVersion(p))
				if (origin == "thread" || origin == "thread_reference") && !mandatory[p.ID] {
					e.ContextIDs = append(e.ContextIDs, p.ID)
				}
				out.WriteByte('\n')
				appendMessage(p.ID, out.String())
				if b.Workflow.Access != nil {
					messages[len(messages)-1].Subject = api.AccessSubject{Namespace: b.Workflow.Access.Namespace, ID: u.ID}
				}
				return nil
			}
			for _, p := range chosen {
				if err := write(p, "thread"); err != nil {
					return Envelope{}, nil, err
				}
			}
			threadCount := len(messages)
			if b.Workflow.Access == nil && len(chosen) < len(eligible) {
				appendMessage("", fmt.Sprintf("[Context omitted: %d posts, %s — %s]\n", len(eligible)-len(chosen), time.UnixMilli(eligible[0].CreateAt).UTC().Format(time.RFC3339), time.UnixMilli(eligible[len(eligible)-1].CreateAt).UTC().Format(time.RFC3339)))
			}
			if b.Workflow.Access == nil && *b.Workflow.Links.Enabled {
				links := []string{}
				for _, p := range chosen {
					body := p.Message
					if len(p.Metadata) > 0 {
						body += "\n" + string(p.Metadata)
					}
					for _, id := range Permalinks(body, b.Workflow.Mattermost.BaseURL) {
						if !slices.Contains(links, id) {
							links = append(links, id)
						}
					}
				}
				for _, id := range links[:min(len(links), b.Workflow.Links.MaxLinks)] {
					p, err := b.Source.Post(ctx, id)
					if err != nil || p.DeleteAt != 0 {
						appendMessage("", fmt.Sprintf("[Linked post %s: unavailable]\n", id))
						continue
					}
					if p.ChannelID == key.Channel && p.Root() == key.Root {
						if !seen[p.ID] {
							origin := "thread"
							if v, ok := knownVersions[p.ID]; !initial && ok && v == PostVersion(p) {
								origin = "thread_reference"
							}
							if origin != "thread_reference" && postCost(p) > min(budget, b.Config.MaxRequestBytes/2)-totalBytes {
								appendMessage("", fmt.Sprintf("[Linked post %s: context_limit_exceeded]\n", p.ID))
								continue
							}
							if err := write(p, origin); err != nil {
								return Envelope{}, nil, err
							}
						}
						continue
					}
					if postCost(p) > min(budget, b.Config.MaxRequestBytes/2)-totalBytes {
						appendMessage("", fmt.Sprintf("[Linked post %s: context_limit_exceeded]\n", p.ID))
						continue
					}
					linked, err := b.Source.Thread(ctx, p.ID)
					if err != nil {
						appendMessage("", fmt.Sprintf("[Linked post %s: unavailable]\n", id))
						continue
					}
					selection := linkedSelection(linked, p.ID, p.Root(), b.Workflow.Links.MaxPosts)
					remaining := min(budget, b.Config.MaxRequestBytes/2) - totalBytes - postCost(p)
					// Reserve room for the exact linked target before optional neighboring posts.
					for _, lp := range selection {
						if lp.ID != p.ID {
							if postCost(lp) > remaining {
								appendMessage("", fmt.Sprintf("[Linked post %s: context_limit_exceeded]\n", lp.ID))
								continue
							}
							remaining -= postCost(lp)
						}
						if lp.DeleteAt == 0 {
							if err := write(lp, "linked_thread"); err != nil {
								return Envelope{}, nil, err
							}
						}
					}
				}
			}
			// Keep the thread in chronological order. Put optional linked context
			// and notices before it so turn/start receives its latest post.
			ordered := make([]InputMessage, 0, len(messages))
			ordered = append(ordered, messages[threadCount:]...)
			messages = append(ordered, messages[:threadCount]...)
			if transferred != nil {
				messages = append(messages, transferred.messages...)
			}
			fits, err := FitsInput(messages, e, b.Config.MaxRequestBytes)
			if err != nil {
				return Envelope{}, nil, err
			}
			if fits {
				return e, messages, nil
			}
			if budget > 0 {
				budget /= 2
				continue
			}
			if count == 1 {
				return e, messages, fmt.Errorf("input_too_large")
			}
			break
		}
	}
	return Envelope{}, nil, nil
}
func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
func linkedSelection(posts []mattermost.Post, target, root string, limit int) []mattermost.Post {
	indices := []int{}
	selected := map[int]bool{}
	add := func(i int) {
		if i >= 0 && i < len(posts) && !selected[i] && len(indices) < limit {
			selected[i] = true
			indices = append(indices, i)
		}
	}
	at := 0
	for i, p := range posts {
		if p.ID == target {
			at = i
			add(i)
		}
	}
	for i, p := range posts {
		if p.ID == root {
			add(i)
		}
	}
	for d := 1; len(indices) < min(limit, len(posts)); d++ {
		add(at - d)
		add(at + d)
	}
	slices.Sort(indices)
	result := make([]mattermost.Post, 0, len(indices))
	for _, i := range indices {
		result = append(result, posts[i])
	}
	return result
}

// PostVersion excludes mutable transport metadata, reactions and reply timestamps.
func PostVersion(p mattermost.Post) Version {
	content := struct {
		Message     string
		Files       []string
		Attachments json.RawMessage
	}{p.Message, p.FileIDs, p.Props["attachments"]}
	return Version{p.ID, p.EditAt, attachments.ObjectHash(content)}
}

// FitsInput applies the same request and environment budgets during initial
// construction and when the connector adds a historical file reference.
func FitsInput(messages []InputMessage, e Envelope, maxBytes int) (bool, error) {
	encoded, err := json.Marshal(struct {
		Messages []InputMessage `json:"messages"`
		Metadata Envelope       `json:"metadata"`
	}{Messages: messages, Metadata: e})
	if err != nil {
		return false, err
	}
	request, _ := json.Marshal(e.Request)
	return len(messages) <= maxInputMessages && len(encoded) < maxBytes*3/4 && len(request) < 60<<10, nil
}
