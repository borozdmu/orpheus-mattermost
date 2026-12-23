package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"gopkg.in/yaml.v3"
)

func TestMentionMarkdown(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{{"@OrPhEuS help", true}, {"@orpheus help", true}, {"привет, @orpheus!", true}, {"`@orpheus`", false}, {"~~~go\n@orpheus\n~~~", false}, {"````\n```\n@orpheus\n````", false}, {"\\@orpheus", false}, {"me@orpheus.example", false}, {"@orpheus-bot", false}, {"**@orpheus**", true}, {"[open](https://example.com/@orpheus)", false}, {"[ask @orpheus](https://example.com)", true}, {"    @orpheus\n", false}} {
		t.Run(tc.body, func(t *testing.T) {
			if got := Mention(tc.body, []string{"orpheus"}); got != tc.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestUnderscoreMention(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{"@counsel_beta проверка", true},
		{"**@counsel_beta**", true},
		{"\x60@counsel_beta\x60", false},
		{"\\@counsel_beta", false},
		{"@counsel_beta_extra", false},
		{"@counsel_**beta**", false},
	} {
		if got := Mention(tc.body, []string{"counsel_beta"}); got != tc.want {
			t.Errorf("Mention(%q) = %v, want %v", tc.body, got, tc.want)
		}
		if Mention(tc.body, []string{"counsel"}) {
			t.Errorf("prefix matched in %q", tc.body)
		}
	}
}

func TestTriggerPolicy(t *testing.T) {
	b, key, _ := builder(t)
	for _, tc := range []struct {
		name, channel, message, kind            string
		file, bot, self, webhook, deleted, want bool
	}{
		{name: "public mention", channel: "O", message: "@orpheus help", want: true},
		{name: "private mention", channel: "P", message: "@orpheus help", want: true},
		{name: "group passive", channel: "G", message: "context only"},
		{name: "DM file only", channel: "D", file: true, want: true},
		{name: "public file only", channel: "O", file: true},
		{name: "empty DM", channel: "D"},
		{name: "system", channel: "D", message: "@orpheus", kind: "system_join_channel"},
		{name: "own bot", channel: "D", message: "@orpheus", self: true},
		{name: "foreign bot", channel: "D", message: "@orpheus", bot: true},
		{name: "webhook", channel: "O", message: "@orpheus", webhook: true},
		{name: "deleted", channel: "D", message: "@orpheus", deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mattermost.Post{ID: key.Root, UserID: id(3), Message: tc.message, Type: tc.kind}
			if tc.file {
				p.FileIDs = []string{id(4)}
			}
			if tc.self {
				p.UserID = b.Bot.ID
			}
			if tc.webhook {
				p.Props = map[string]json.RawMessage{"from_webhook": json.RawMessage(`true`)}
			}
			if tc.deleted {
				p.DeleteAt = 1
			}
			if got := b.Trigger(p, mattermost.Channel{Type: tc.channel}, true, mattermost.User{IsBot: tc.bot}); got != tc.want {
				t.Fatal("unexpected trigger", got)
			}
		})
	}
}
func id(n int) string { return fmt.Sprintf("%026d", n) }

type contextSource struct {
	posts         map[string]mattermost.Post
	threads       int
	users         map[string]mattermost.User
	channels      map[string]mattermost.Channel
	channelCalls  map[string]int
	channelErrors map[string]error
}

func (s *contextSource) Post(_ context.Context, id string) (mattermost.Post, error) {
	p, ok := s.posts[id]
	if !ok {
		return p, &mattermost.HTTPError{Status: 404}
	}
	return p, nil
}
func (s *contextSource) Thread(_ context.Context, id string) ([]mattermost.Post, error) {
	s.threads++
	p := s.posts[id]
	var out []mattermost.Post
	for _, v := range s.posts {
		if v.Root() == p.Root() {
			out = append(out, v)
		}
	}
	mattermost.Sort(out)
	return out, nil
}
func (s *contextSource) User(_ context.Context, id string) (mattermost.User, error) {
	if user, ok := s.users[id]; ok {
		return user, nil
	}
	return mattermost.User{ID: id, Username: "human"}, nil
}
func (s *contextSource) Channel(_ context.Context, id string) (mattermost.Channel, error) {
	s.channelCalls[id]++
	if err := s.channelErrors[id]; err != nil {
		return mattermost.Channel{}, err
	}
	if channel, ok := s.channels[id]; ok {
		return channel, nil
	}
	return mattermost.Channel{}, &mattermost.HTTPError{Status: 403}
}
func (s *contextSource) Files(_ context.Context, post string) ([]mattermost.FileInfo, error) {
	var out []mattermost.FileInfo
	for _, id := range s.posts[post].FileIDs {
		out = append(out, mattermost.FileInfo{ID: id, PostID: post, Name: "test.png", MIME: "image/png", Size: 3})
	}
	return out, nil
}
func builder(t *testing.T) (Builder, Key, *contextSource) {
	t.Helper()
	t.Setenv("ORPHEUS_BASE_URL", "http://orpheus:8080")
	t.Setenv("WORKFLOWS_DIR", "../../workflows")
	c, e := config.Load()
	if e != nil {
		t.Fatal(e)
	}
	c.Workflows[0].Since = time.Unix(0, 0)
	s := &contextSource{posts: map[string]mattermost.Post{}, users: map[string]mattermost.User{}, channels: map[string]mattermost.Channel{}, channelCalls: map[string]int{}, channelErrors: map[string]error{}}
	key := Key{"chat", "assistant", id(1), id(2)}
	return Builder{Source: s, Config: c, Workflow: c.Workflows[0], Bot: mattermost.User{ID: id(9), Username: "orpheus"}}, key, s
}

func buildJoined(b Builder, ctx context.Context, key Key, channel mattermost.Channel, posts []mattermost.Post, snapshot Snapshot, initial bool, now time.Time) (Envelope, string, error) {
	env, messages, err := b.BuildMessages(ctx, key, channel, posts, snapshot, initial, now)
	var out strings.Builder
	for _, message := range messages {
		out.WriteString(message.Text)
	}
	return env, out.String(), err
}

func TestAdmissionFreezesLocalFiles(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		b, key, _ := builder(t)
		b.Workflow.Access = &config.Access{LocalServices: true, LocalFiles: enabled}
		post := mattermost.Post{ID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 1000, Message: "@orpheus help"}
		env, messages, err := b.BuildMessages(t.Context(), key, mattermost.Channel{Type: "O"}, []mattermost.Post{post}, Snapshot{}, true, time.Unix(10, 0))
		if err != nil || len(messages) == 0 || env.LocalFiles != enabled {
			t.Fatal("admission did not freeze local output policy", env.LocalFiles, len(messages), err)
		}
		b.Workflow.Access.LocalFiles = !enabled
		if env.LocalFiles != enabled {
			t.Fatal("accepted contract changed with workflow")
		}
	}
}

func TestAdmissionFreezesOriginalLocalFiles(t *testing.T) {
	for _, c := range []struct{ files, original, want bool }{{true, true, true}, {true, false, false}, {false, true, false}} {
		b, key, _ := builder(t)
		b.Workflow.Access = &config.Access{LocalServices: true, LocalFiles: c.files, LocalFilesOriginal: c.original}
		post := mattermost.Post{ID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 1000, Message: "@orpheus help"}
		env, _, err := b.BuildMessages(t.Context(), key, mattermost.Channel{Type: "O"}, []mattermost.Post{post}, Snapshot{}, true, time.Unix(10, 0))
		if err != nil || env.LocalFilesOriginal != c.want {
			t.Fatal("admission did not freeze original output policy", c, env.LocalFilesOriginal, err)
		}
		b.Workflow.Access.LocalFilesOriginal = !c.original
		if env.LocalFilesOriginal != c.want {
			t.Fatal("accepted contract changed with workflow")
		}
	}
}

func firstPostFrontMatter(t *testing.T, text string) map[string]any {
	t.Helper()
	body, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		t.Fatal("missing post front matter")
	}
	front, _, ok := strings.Cut(body, "\n---\n")
	if !ok {
		t.Fatal("unclosed post front matter")
	}
	var fields map[string]any
	if err := yaml.Unmarshal([]byte(front), &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func TestBuildMessagesKeepsPostsSeparate(t *testing.T) {
	b, key, source := builder(t)
	b.Workflow.MessageBatchWindow = config.Duration(2 * time.Second)
	first := mattermost.Post{ID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 1000, Message: "@orpheus first"}
	second := mattermost.Post{ID: id(4), RootID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 1100, Message: "@orpheus second"}
	source.posts[first.ID], source.posts[second.ID] = first, second
	env, messages, err := b.BuildMessages(t.Context(), key, mattermost.Channel{Type: "O"}, []mattermost.Post{first, second}, Snapshot{}, true, time.Unix(10, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || messages[0].PostID != first.ID || messages[1].PostID != second.ID || !strings.Contains(messages[0].Text, "@orpheus first") || !strings.Contains(messages[1].Text, "@orpheus second") || strings.Contains(messages[0].Text, "@orpheus second") || strings.Contains(messages[1].Text, "@orpheus first") {
		t.Fatalf("posts merged or reordered: %+v", messages)
	}
	if len(env.TriggerIDs) != 2 {
		t.Fatalf("triggers: %+v", env.TriggerIDs)
	}
	if messages[len(messages)-1].PostID != env.TriggerIDs[len(env.TriggerIDs)-1] {
		t.Fatalf("last message is not latest trigger: %+v", messages)
	}
}

func TestBuildMessagesLeavesThreadAfterLinkedContext(t *testing.T) {
	b, key, source := builder(t)
	b.Workflow.MessageBatchWindow = config.Duration(2 * time.Second)
	linked := mattermost.Post{ID: id(100), ChannelID: key.Channel, UserID: id(3), CreateAt: 500, Message: "linked context"}
	trigger := mattermost.Post{ID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 1000, Message: "@orpheus read https://chat.example.com/team/pl/" + linked.ID}
	continuation := mattermost.Post{ID: id(4), RootID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 1500, Message: "and also Y"}
	source.posts[linked.ID], source.posts[trigger.ID], source.posts[continuation.ID] = linked, trigger, continuation
	env, messages, err := b.BuildMessages(t.Context(), key, mattermost.Channel{Type: "O"}, []mattermost.Post{trigger, continuation}, Snapshot{}, true, time.Unix(10, 0))
	if err != nil || len(messages) != 3 || messages[0].PostID != linked.ID || messages[1].PostID != trigger.ID || messages[2].PostID != continuation.ID || env.Anchor != trigger.ID {
		t.Fatalf("linked context displaced thread posts: %+v %v", messages, err)
	}
	if !strings.Contains(messages[0].Text, "linked context") {
		t.Fatalf("linked context absent: %+v", messages)
	}
}

func TestBuildMessagesKeepsContinuationAfterTrigger(t *testing.T) {
	b, key, source := builder(t)
	b.Workflow.MessageBatchWindow = config.Duration(2 * time.Second)
	trigger := mattermost.Post{ID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 1000, Message: "@orpheus do X"}
	continuation := mattermost.Post{ID: id(4), RootID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 1500, Message: "and also Y"}
	source.posts[trigger.ID], source.posts[continuation.ID] = trigger, continuation
	env, messages, err := b.BuildMessages(t.Context(), key, mattermost.Channel{Type: "O"}, []mattermost.Post{trigger, continuation}, Snapshot{}, true, time.Unix(10, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(env.TriggerIDs) != 1 || env.TriggerIDs[0] != trigger.ID || len(messages) != 2 || messages[0].PostID != trigger.ID || messages[1].PostID != continuation.ID {
		t.Fatalf("thread chronology changed: triggers=%v messages=%+v", env.TriggerIDs, messages)
	}
}

func TestBuildMessagesZeroWindowStartsWithFirstTrigger(t *testing.T) {
	b, key, source := builder(t)
	first := mattermost.Post{ID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 2000, Message: "@orpheus first"}
	second := mattermost.Post{ID: id(4), RootID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 2100, Message: "@orpheus second"}
	source.posts[first.ID], source.posts[second.ID] = first, second
	env, messages, err := b.BuildMessages(t.Context(), key, mattermost.Channel{Type: "O"}, []mattermost.Post{first, second}, Snapshot{}, true, time.UnixMilli(1000))
	if err != nil {
		t.Fatal(err)
	}
	if env.Anchor != first.ID || env.WindowEnd != first.CreateAt || len(env.TriggerIDs) != 1 || env.TriggerIDs[0] != first.ID || len(messages) != 1 || messages[0].PostID != first.ID {
		t.Fatalf("zero-window request was delayed or included a later post: envelope=%+v messages=%+v", env, messages)
	}
}

func TestPostFrontMatterShowsFilesOnlyWhenPresent(t *testing.T) {
	b, key, source := builder(t)
	post := mattermost.Post{ID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 1000, Message: "@orpheus hello"}
	source.posts[post.ID] = post
	env, text, err := buildJoined(b, t.Context(), key, mattermost.Channel{Type: "O"}, []mattermost.Post{post}, Snapshot{}, true, time.Unix(10, 0))
	if err != nil {
		t.Fatal(err)
	}
	fields := firstPostFrontMatter(t, text)
	if _, ok := fields["attachments"]; ok || len(env.Request.Files) != 0 {
		t.Fatalf("text-only post contains files: %s", text)
	}
	post.FileIDs = []string{id(4)}
	source.posts[post.ID] = post
	env, text, err = buildJoined(b, t.Context(), key, mattermost.Channel{Type: "O"}, []mattermost.Post{post}, Snapshot{}, true, time.Unix(10, 0))
	if err != nil {
		t.Fatal(err)
	}
	fields = firstPostFrontMatter(t, text)
	files, ok := fields["attachments"].([]any)
	if !ok || len(files) != 1 {
		t.Fatalf("front matter attachments = %#v", fields["attachments"])
	}
	file, ok := files[0].(map[string]any)
	if !ok || file["path"] != env.Request.Files[0].Path || file["file_id"] != id(4) {
		t.Fatalf("front matter file = %#v", files[0])
	}
}

type unavailableFilesSource struct{ *contextSource }

func (s unavailableFilesSource) Files(context.Context, string) ([]mattermost.FileInfo, error) {
	return nil, fmt.Errorf("source unavailable")
}

func TestPostFrontMatterMarksUnavailableSourceFile(t *testing.T) {
	b, key, source := builder(t)
	b.Source = unavailableFilesSource{source}
	post := mattermost.Post{ID: key.Root, ChannelID: key.Channel, UserID: id(3), CreateAt: 1000, Message: "@orpheus inspect", FileIDs: []string{id(4)}}
	source.posts[post.ID] = post
	env, text, err := buildJoined(b, t.Context(), key, mattermost.Channel{Type: "O"}, []mattermost.Post{post}, Snapshot{}, true, time.Unix(10, 0))
	if err != nil {
		t.Fatal(err)
	}
	fields := firstPostFrontMatter(t, text)
	files := fields["attachments"].([]any)
	file := files[0].(map[string]any)
	if file["status"] != "source_access_failed" || file["path"] != nil || len(env.Request.Files) != 0 {
		t.Fatalf("unavailable file was presented as ready: %#v", file)
	}
}
func TestSameThreadReferenceDeduplicatesFiles(t *testing.T) {
	b, k, s := builder(t)
	posts := []mattermost.Post{{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: "original", FileIDs: []string{id(4)}}, {ID: id(5), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2000, Message: "@orpheus see https://chat.example.com/team/pl/" + k.Root}}
	for _, p := range posts {
		s.posts[p.ID] = p
	}
	e, body, err := buildJoined(b, t.Context(), k, mattermost.Channel{Type: "O"}, posts, Snapshot{}, true, time.Unix(10, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Request.Files) != 1 || s.threads != 0 || strings.Count(body, "post_id: "+k.Root) != 1 || strings.Count(body, "original") != 1 {
		t.Fatal("duplicate context or attachment", s.threads, len(e.Request.Files))
	}
}
func TestLinkedFarTargetAcrossChannels(t *testing.T) {
	b, k, s := builder(t)
	linkedRoot := id(100)
	target := id(250)
	for i := 100; i < 300; i++ {
		root := linkedRoot
		if i == 100 {
			root = ""
		}
		s.posts[id(i)] = mattermost.Post{ID: id(i), RootID: root, ChannelID: k.Channel, UserID: id(3), CreateAt: int64(i), Message: fmt.Sprintf("body-%d", i)}
	}
	p := s.posts[target]
	p.FileIDs = []string{id(700)}
	s.posts[target] = p
	trigger := mattermost.Post{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: "@orpheus https://chat.example.com/team/pl/" + target}
	s.posts[k.Root] = trigger
	env, text, e := buildJoined(b, t.Context(), k, mattermost.Channel{Type: "O"}, []mattermost.Post{trigger}, Snapshot{}, true, time.Unix(10, 0))
	if e != nil || !strings.Contains(text, "body-250") || len(env.Request.Files) != 1 {
		t.Fatal("linked target missing", e)
	}
	for i := 100; i < 300; i++ {
		linked := s.posts[id(i)]
		linked.ChannelID = id(800)
		s.posts[linked.ID] = linked
	}
	s.threads = 0
	env, text, e = buildJoined(b, t.Context(), k, mattermost.Channel{Type: "O"}, []mattermost.Post{trigger}, Snapshot{}, true, time.Unix(10, 0))
	if e != nil || !strings.Contains(text, "body-250") || len(env.Request.Files) != 1 || env.Request.Files[0].ChannelID != id(800) || s.threads != 1 {
		t.Fatal("accessible cross-channel context missing", e)
	}
	delete(s.posts, target)
	s.threads = 0
	env, text, e = buildJoined(b, t.Context(), k, mattermost.Channel{Type: "O"}, []mattermost.Post{trigger}, Snapshot{}, true, time.Unix(10, 0))
	if e != nil || !strings.Contains(text, "unavailable") || strings.Contains(text, "body-250") || len(env.Request.Files) != 0 || s.threads != 0 {
		t.Fatal("inaccessible cross-channel context expanded", e)
	}
}
func TestContextDoesNotConsumeTrigger(t *testing.T) {
	b, k, s := builder(t)
	post := mattermost.Post{ID: id(5), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2000, Message: "@orpheus new"}
	s.posts[post.ID] = post
	old := Envelope{Schema: 1, Source: k.Source, Workflow: k.Workflow, Channel: k.Channel, Root: k.Root, Anchor: k.Root, TriggerIDs: []string{k.Root}, ContextIDs: []string{post.ID}, Kind: "initial", Render: Render{Version: 1, MaxChars: 12000}}
	metadata, _ := json.Marshal(old)
	snapshot := Snapshot{Sessions: []Session{{Messages: []Message{{Role: "user", Delivery: "delivered", Text: "previous", Metadata: metadata}}}}}
	env, _, err := buildJoined(b, t.Context(), k, mattermost.Channel{Type: "O"}, []mattermost.Post{post}, snapshot, false, time.Unix(10, 0))
	if err != nil || len(env.TriggerIDs) != 1 || env.TriggerIDs[0] != post.ID {
		t.Fatal("passive context consumed trigger", err)
	}
}
func TestOperationIncludesGeneration(t *testing.T) {
	k := Key{"s", "w", "c", "r"}
	if k.Operation("a", "session", "target", "old") == k.Operation("a", "session", "target", "new") {
		t.Fatal("generations collide")
	}
}

func TestKnownSameThreadReferenceAndEditedVersion(t *testing.T) {
	b, k, source := builder(t)
	original := mattermost.Post{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: "ORIGINAL_BODY", FileIDs: []string{id(4)}}
	old := Envelope{Schema: 1, Anchor: id(8), Kind: "initial", TriggerIDs: []string{id(8)}, ContextIDs: []string{k.Root}, Versions: []Version{PostVersion(original)}, Render: Render{Version: 1, MaxChars: 12000}}
	metadata, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := Snapshot{Sessions: []Session{{Messages: []Message{{Role: "user", Delivery: "delivered", Text: "previous request", Metadata: metadata}}}}}
	trigger := mattermost.Post{ID: id(5), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2000, Message: "@orpheus see https://chat.example.com/team/pl/" + k.Root}
	source.posts[original.ID] = original
	source.posts[trigger.ID] = trigger
	env, body, err := buildJoined(b, t.Context(), k, mattermost.Channel{Type: "O"}, []mattermost.Post{original, trigger}, snapshot, false, time.Unix(10, 0))
	if err != nil || len(env.Request.Files) != 1 || source.threads != 0 || strings.Contains(body, "ORIGINAL_BODY") || strings.Count(body, "post_id: "+k.Root) != 1 {
		t.Fatal("known same-thread context duplicated or files missing", err, body)
	}
	at := strings.Index(body, "---\nkind: thread_reference\n")
	if at < 0 {
		t.Fatal("missing reference metadata")
	}
	_, referenceBody, ok := strings.Cut(body[at:], "\n---\n")
	referenceBody, _, _ = strings.Cut(referenceBody, "\n\n---\nkind:")
	if !ok || strings.TrimSpace(referenceBody) != "" {
		t.Fatalf("previously delivered post has a repeated body: %q", referenceBody)
	}
	original.Message = "EDITED_BODY"
	original.UpdateAt = 3000
	source.posts[original.ID] = original
	_, body, err = buildJoined(b, t.Context(), k, mattermost.Channel{Type: "O"}, []mattermost.Post{original, trigger}, snapshot, false, time.Unix(10, 0))
	if err != nil || !strings.Contains(body, "EDITED_BODY") || source.threads != 0 {
		t.Fatal("edited reference not refreshed", err)
	}
}
func TestOversizedLinkedPostDoesNotRejectTrigger(t *testing.T) {
	b, k, source := builder(t)
	b.Config.MaxRequestBytes = 20000
	trigger := mattermost.Post{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: "@orpheus see https://chat.example.com/team/pl/" + id(6)}
	source.posts[id(6)] = mattermost.Post{ID: id(6), ChannelID: k.Channel, UserID: id(3), Message: strings.Repeat("huge", 10000)}
	env, body, err := buildJoined(b, t.Context(), k, mattermost.Channel{Type: "O"}, []mattermost.Post{trigger}, Snapshot{}, true, time.Unix(10, 0))
	if err != nil || len(env.TriggerIDs) != 1 || !strings.Contains(body, "context_limit_exceeded") || source.threads != 0 {
		t.Fatal("linked context blocked required input", err)
	}
}

func TestPostVersionIgnoresReplyAndReactionMetadata(t *testing.T) {
	p := mattermost.Post{ID: id(1), Message: "request", FileIDs: []string{id(2)}}
	version := PostVersion(p)
	p.UpdateAt = 9000
	p.Metadata = []byte(`{"reactions":[{"emoji":"+1"}]}`)
	p.Props = map[string]json.RawMessage{"unrelated": json.RawMessage(`true`)}
	if PostVersion(p) != version {
		t.Fatal("transport metadata changed input version")
	}
	p.Props["attachments"] = json.RawMessage(`[{"text":"card"}]`)
	if PostVersion(p) == version {
		t.Fatal("card edit ignored")
	}
}
func TestContinuationSkipsOwnPostsExceptExplicitReferences(t *testing.T) {
	b, k, source := builder(t)
	answer := mattermost.Post{ID: id(10), RootID: k.Root, ChannelID: k.Channel, UserID: b.Bot.ID, CreateAt: 1000, Message: "PREVIOUS_ANSWER", FileIDs: []string{id(11)}}
	trigger := mattermost.Post{ID: id(12), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 4000, Message: "@orpheus next"}
	source.posts[answer.ID] = answer
	source.posts[trigger.ID] = trigger
	for _, initial := range []bool{false, true} {
		env, body, err := buildJoined(b, t.Context(), k, mattermost.Channel{Type: "O"}, []mattermost.Post{answer, trigger}, Snapshot{}, initial, time.Unix(10, 0))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(body, "PREVIOUS_ANSWER") != initial || (len(env.Request.Files) > 0) != initial {
			t.Fatal("own answer context mismatch", initial)
		}
	}
	trigger.Message += " https://chat.example.com/team/pl/" + answer.ID
	env, body, err := buildJoined(b, t.Context(), k, mattermost.Channel{Type: "O"}, []mattermost.Post{answer, trigger}, Snapshot{}, false, time.Unix(10, 0))
	if err != nil || !strings.Contains(body, "PREVIOUS_ANSWER") || len(env.Request.Files) != 1 {
		t.Fatal("explicit output reference lost", err)
	}
}
func TestPassiveFilesShrinkToTransportBudget(t *testing.T) {
	b, k, source := builder(t)
	var posts []mattermost.Post
	for i := range 250 {
		p := mattermost.Post{ID: id(100 + i), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: int64(1000 + i), Message: "screenshot", FileIDs: []string{id(1000 + i)}}
		posts = append(posts, p)
		source.posts[p.ID] = p
	}
	trigger := mattermost.Post{ID: id(400), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 4000, Message: "@orpheus summarize"}
	posts = append(posts, trigger)
	env, body, err := buildJoined(b, t.Context(), k, mattermost.Channel{Type: "O"}, posts, Snapshot{}, true, time.Unix(10, 0))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(env.Request)
	if len(raw) >= 60<<10 || !strings.Contains(body, "Context omitted") || len(env.TriggerIDs) != 1 || env.TriggerIDs[0] != trigger.ID || len(env.Request.Files) >= 250 {
		t.Fatal("passive file history blocked required input")
	}
}

func TestTransferRestoresReferencesAndLaterAnswerWithoutPendingTriggers(t *testing.T) {
	b, k, source := builder(t)
	original := mattermost.Post{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: "ORIGINAL_BODY", FileIDs: []string{id(4)}}
	initial := Envelope{Schema: 1, Anchor: k.Root, Kind: "initial", TriggerIDs: []string{k.Root}, Versions: []Version{PostVersion(original)}, Render: Render{Version: 1, MaxChars: 12000}}
	raw, err := json.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := Snapshot{Sessions: []Session{{Messages: []Message{{Role: "user", Delivery: "delivered", Metadata: raw}}}}}
	clarification := mattermost.Post{ID: id(5), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2000, Message: "@orpheus clarify https://chat.example.com/team/pl/" + k.Root}
	source.posts[original.ID], source.posts[clarification.ID] = original, clarification
	channel := mattermost.Channel{ID: k.Channel, Type: "O"}
	env, messages, err := b.BuildMessages(t.Context(), k, channel, []mattermost.Post{original, clarification}, snapshot, false, time.Unix(10, 0))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(env)
	saved, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Sessions[0].Messages = append(snapshot.Sessions[0].Messages, Message{Role: "user", Delivery: "rejected", Metadata: saved})
	env.Predecessor = "rejected-message"
	answer := mattermost.Post{ID: id(6), RootID: k.Root, ChannelID: k.Channel, UserID: b.Bot.ID, CreateAt: 40000, Message: "PREVIOUS_FINAL_ANSWER"}
	next := mattermost.Post{ID: id(7), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: env.WindowEnd, Message: "@orpheus NEXT_PENDING_REQUEST"}
	passive := mattermost.Post{ID: id(9), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 50000, Message: "LATER_PASSIVE_CONTEXT"}
	posts := []mattermost.Post{original, clarification, next, answer, passive}
	got, body, err := b.RebuildTransfer(t.Context(), k, channel, posts, snapshot, env, messages, time.Unix(20, 0))
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, m := range body {
		text.WriteString(m.Text)
	}
	out := text.String()
	if !strings.Contains(out, "ORIGINAL_BODY") || !strings.Contains(out, "PREVIOUS_FINAL_ANSWER") || !strings.Contains(out, "LATER_PASSIVE_CONTEXT") || strings.Contains(out, "NEXT_PENDING_REQUEST") || len(got.Request.Files) != 1 {
		t.Fatal("incomplete or premature context", out, got.Request)
	}
	if strings.Index(out, "PREVIOUS_FINAL_ANSWER") > strings.Index(out, "@orpheus clarify") {
		t.Fatal("clarification was not last", out)
	}
	if len(got.TriggerIDs) != 1 || got.TriggerIDs[0] != clarification.ID || got.Predecessor != "rejected-message" {
		t.Fatal("transfer identity changed", got)
	}
	// Rebuilding cannot mutate the saved envelope or accumulate attachment metadata.
	env.Predecessor = ""
	after, _ := json.Marshal(env)
	if string(before) != string(after) {
		t.Fatal("mutated saved envelope")
	}
	saved, _ = json.Marshal(got)
	snapshot.Sessions = append(snapshot.Sessions, Session{Messages: []Message{{Role: "user", Delivery: "delivered", Metadata: saved}}})
	_, following, err := b.BuildMessages(t.Context(), k, channel, posts, snapshot, false, time.Unix(30, 0))
	if err != nil {
		t.Fatal(err)
	}
	text.Reset()
	for _, m := range following {
		text.WriteString(m.Text)
	}
	if !strings.Contains(text.String(), "NEXT_PENDING_REQUEST") || strings.Contains(text.String(), "PREVIOUS_FINAL_ANSWER") || strings.Contains(text.String(), "LATER_PASSIVE_CONTEXT") {
		t.Fatal("next trigger lost or context repeated", text.String())
	}
}

func TestRebuildSingleHumanFollowUpIsLimitedToSelectedPosts(t *testing.T) {
	b, key, source := builder(t)
	b.Workflow.StartOnMention = new(true)
	b.Workflow.AutoContinueSingleHumanThreads = new(true)
	b.Config.AutoContinueFrom = time.UnixMilli(1000)
	channel := mattermost.Channel{ID: key.Channel, Type: "P"}
	reply := mattermost.Post{ID: id(4), UserID: id(3), ChannelID: key.Channel, RootID: key.Root, Message: "continue", CreateAt: 3000}
	source.users[reply.UserID] = mattermost.User{ID: reply.UserID, Username: "human"}
	selected := []string{reply.ID}
	now := time.Unix(60, 0)
	for _, mode := range []string{"private", "open", "group", "disabled", "too early", "bot", "webhook", "deleted", "other thread", "other channel", "other message", "extra post"} {
		t.Run(mode, func(t *testing.T) {
			test, ch, p := b, channel, reply
			switch mode {
			case "open":
				ch.Type = "O"
			case "group":
				ch.Type = "G"
			case "disabled":
				test.Workflow.AutoContinueSingleHumanThreads = new(false)
			case "too early":
				p.CreateAt = 900
			case "bot":
				p.UserID = id(7)
				source.users[p.UserID] = mattermost.User{ID: p.UserID, IsBot: true}
			case "webhook":
				p.Props = map[string]json.RawMessage{"from_webhook": []byte("true")}
			case "deleted":
				p.DeleteAt = 4000
			case "other thread":
				p.RootID = id(6)
			case "other channel":
				p.ChannelID = id(6)
			case "other message":
				p.ID = id(8)
			}
			posts := []mattermost.Post{p}
			if mode == "extra post" {
				posts = append(posts, p)
			}
			env, _, err := test.RebuildTriggers(t.Context(), key, ch, posts, selected, now)
			if mode == "private" || mode == "open" {
				if err != nil || env.Anchor != reply.ID || len(env.TriggerIDs) != 1 {
					t.Fatal("lost selected follow-up", err)
				}
			} else if err == nil && len(env.TriggerIDs) != 0 {
				t.Fatal("unexpected admission")
			}
		})
	}
	// Rebuilding a request cannot enable automatic admission in the next thread.
	env, _, err := b.BuildMessages(t.Context(), key, channel, []mattermost.Post{reply}, Snapshot{}, true, now)
	if err != nil || len(env.TriggerIDs) != 0 {
		t.Fatal("ordinary admission changed", err)
	}
}

func TestSingleHumanContinuesOpenAndPrivateThreadsWithoutMention(t *testing.T) {
	b, key, source := builder(t)
	enabled := true
	b.Workflow.AutoContinueSingleHumanThreads = &enabled
	b.Config.AutoContinueFrom = time.UnixMilli(0).UTC()
	b.FirstAnswerAt = time.UnixMilli(2000)
	human, other, botUser := id(3), id(4), id(7)
	source.users[human] = mattermost.User{ID: human, Username: "nata"}
	source.users[other] = mattermost.User{ID: other, Username: "other"}
	source.users[botUser] = mattermost.User{ID: botUser, Username: "helper", IsBot: true}
	root := mattermost.Post{ID: key.Root, ChannelID: key.Channel, UserID: human, CreateAt: 1000, Message: "@orpheus start"}
	botPost := mattermost.Post{ID: id(8), RootID: key.Root, ChannelID: key.Channel, UserID: botUser, CreateAt: 1500, Message: "status"}
	reply := mattermost.Post{ID: id(5), RootID: key.Root, ChannelID: key.Channel, UserID: human, CreateAt: 3000, Message: "продолжи"}
	snapshot := Snapshot{Sessions: []Session{{ID: "session"}}}
	for _, kind := range []string{"O", "P"} {
		b.ThreadPosts = []mattermost.Post{root, botPost, reply}
		env, _, err := b.BuildMessages(t.Context(), key, mattermost.Channel{ID: key.Channel, Type: kind}, []mattermost.Post{reply}, snapshot, false, time.Unix(10, 0))
		if err != nil || len(env.TriggerIDs) != 1 || env.TriggerIDs[0] != reply.ID {
			t.Fatalf("channel %s follow-up was not accepted: %v %v", kind, env.TriggerIDs, err)
		}
	}
	second := mattermost.Post{ID: id(6), RootID: key.Root, ChannelID: key.Channel, UserID: other, CreateAt: 2500, Message: "я тоже"}
	b.ThreadPosts = []mattermost.Post{root, second, reply}
	env, _, err := b.BuildMessages(t.Context(), key, mattermost.Channel{ID: key.Channel, Type: "P"}, []mattermost.Post{reply}, snapshot, false, time.Unix(10, 0))
	if err != nil || len(env.TriggerIDs) != 0 {
		t.Fatal("second human continued without a mention", env.TriggerIDs, err)
	}
	mentioned := reply
	mentioned.ID = id(9)
	mentioned.Message = "@orpheus продолжи"
	mentioned.CreateAt = 3500
	env, _, err = b.BuildMessages(t.Context(), key, mattermost.Channel{ID: key.Channel, Type: "P"}, []mattermost.Post{mentioned}, snapshot, false, time.Unix(10, 0))
	if err != nil || len(env.TriggerIDs) != 1 || env.TriggerIDs[0] != mentioned.ID {
		t.Fatal("explicit mention stopped working", env.TriggerIDs, err)
	}
	b.ThreadPosts = []mattermost.Post{root, reply}
	env, _, err = b.BuildMessages(t.Context(), key, mattermost.Channel{ID: key.Channel, Type: "G"}, []mattermost.Post{reply}, snapshot, false, time.Unix(10, 0))
	if err != nil || len(env.TriggerIDs) != 0 {
		t.Fatal("group thread continued without a mention", env.TriggerIDs, err)
	}
	b.Config.AutoContinueFrom = time.UnixMilli(4000).UTC()
	env, _, err = b.BuildMessages(t.Context(), key, mattermost.Channel{ID: key.Channel, Type: "P"}, []mattermost.Post{reply}, snapshot, false, time.Unix(10, 0))
	if err != nil || len(env.TriggerIDs) != 0 {
		t.Fatal("reply before the cutoff was accepted", env.TriggerIDs, err)
	}
	disabled := false
	b.Workflow.AutoContinueSingleHumanThreads = &disabled
	b.Config.AutoContinueFrom = time.UnixMilli(0).UTC()
	env, _, err = b.BuildMessages(t.Context(), key, mattermost.Channel{ID: key.Channel, Type: "P"}, []mattermost.Post{reply}, snapshot, false, time.Unix(10, 0))
	if err != nil || len(env.TriggerIDs) != 0 {
		t.Fatal("disabled workflow continued without a mention", env.TriggerIDs, err)
	}
}

func TestCompactSelectelContext(t *testing.T) {
	const url = "https://chat.example.com/team/pl/"
	for _, tc := range []struct {
		name                  string
		budget                int
		rootSize, requestSize int
	}{
		{"long root and mandatory request", 256, 2000, 1000},
		{"direct targets exceed remaining history", 1200, 100, 100},
		{"only mandatory input exceeds history", 256, 0, 2000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, k, source := builder(t)
			b.Workflow.InitialContextTokens = tc.budget
			root := mattermost.Post{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: "@orpheus Selectel: compare three models. " + strings.Repeat("x", tc.rootSize) + "Use RUB including VAT. " + url + id(4)}
			same := mattermost.Post{ID: id(4), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1100, Message: "Exact region: ru-3", FileIDs: []string{id(41)}}
			other := mattermost.Post{ID: id(5), RootID: k.Root, ChannelID: k.Channel, UserID: id(7), CreateAt: 1200, Message: "UNRELATED", FileIDs: []string{id(51)}}
			linked := mattermost.Post{ID: id(6), RootID: id(60), ChannelID: id(61), UserID: id(3), CreateAt: 900, Message: "Price list " + strings.Repeat("y", 4000), FileIDs: []string{id(62)}}
			neighbor := mattermost.Post{ID: id(60), ChannelID: id(61), UserID: id(7), CreateAt: 800, Message: "UNRELATED LINKED ROOT", FileIDs: []string{id(63)}}
			trigger := mattermost.Post{ID: id(8), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2000, Message: "@orpheus " + strings.Repeat("z", tc.requestSize) + " finish " + url + linked.ID}
			posts := []mattermost.Post{root, same, other, trigger}
			if tc.rootSize == 0 {
				trigger.Message += " " + url + same.ID
				posts = []mattermost.Post{trigger}
			}
			for _, post := range []mattermost.Post{root, same, other, linked, neighbor, trigger} {
				source.posts[post.ID] = post
			}
			old := Envelope{Schema: 1, Anchor: k.Root, Kind: "initial", TriggerIDs: []string{k.Root}, Versions: []Version{PostVersion(root)}, Render: Render{Version: 1, MaxChars: 12000}}
			raw, err := json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			history := Snapshot{Sessions: []Session{{Messages: []Message{{Role: "user", Delivery: "delivered", Metadata: raw}}}}}
			channel := mattermost.Channel{ID: k.Channel, Type: "O"}
			env, body, err := buildJoined(b, t.Context(), k, channel, posts, history, true, time.Unix(10, 0))
			if err != nil || len(env.TriggerIDs) != 1 || env.Anchor != trigger.ID || env.TriggerIDs[0] != trigger.ID {
				t.Fatal("expected only the new request", env.TriggerIDs, err)
			}
			for _, p := range []mattermost.Post{root, trigger, same, linked} {
				if p.ID == root.ID && tc.rootSize == 0 {
					continue
				}
				if strings.Count(body, p.Message) != 1 {
					t.Errorf("missing or repeated post %s", p.ID)
				}
			}
			if strings.Contains(body, "UNRELATED") || strings.Contains(body, "context_limit_exceeded") || len(env.Request.Files) != 2 {
				t.Errorf("unexpected context: neighbor=%v, limit=%v, files=%d", strings.Contains(body, "UNRELATED"), strings.Contains(body, "context_limit_exceeded"), len(env.Request.Files))
			}
			for _, p := range []mattermost.Post{same, linked} {
				if strings.Count(body, "\"file_id\":\""+p.FileIDs[0]+"\"") != 1 {
					t.Errorf("expected exactly one file reference for post %s", p.ID)
				}
			}
			raw, err = json.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			history.Sessions[0].Messages = append(history.Sessions[0].Messages, Message{Role: "user", Delivery: "delivered", Metadata: raw})
			if _, again, err := b.BuildMessages(t.Context(), k, channel, posts, history, true, time.Unix(10, 0)); err != nil || len(again) != 0 {
				t.Fatal("accepted input was replayed", err)
			}
		})
	}
}

func TestCompactContextKeepsLimitsAndScope(t *testing.T) {
	const url = "https://chat.example.com/team/pl/"
	for _, tc := range []struct {
		name                           string
		protected, disabled, oversized bool
	}{
		{name: "root exceeds transport"},
		{name: "protected", protected: true},
		{name: "links disabled", disabled: true},
		{name: "request exceeds transport", oversized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, k, s := builder(t)
			b.Workflow.InitialContextTokens = 256
			b.Config.MaxRequestBytes = 20000
			if tc.protected {
				b.Workflow.Access = &config.Access{Namespace: "participant"}
				b.TriggerOnly = true
			}
			if tc.disabled {
				b.Workflow.Links.Enabled = new(false)
			}
			root := mattermost.Post{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: strings.Repeat("x", 32000)}
			target := mattermost.Post{ID: id(5), ChannelID: id(7), UserID: id(3), CreateAt: 1000, Message: "EXACT", FileIDs: []string{id(51)}}
			deleted := mattermost.Post{ID: id(6), ChannelID: id(7), UserID: id(4), DeleteAt: 1500, Message: "DELETED", FileIDs: []string{id(61)}}
			trigger := mattermost.Post{ID: id(8), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2000, Message: "@orpheus " + url + target.ID + " " + url + deleted.ID + " " + url + id(80) + " https://foreign.example/pl/" + id(81)}
			if tc.oversized {
				trigger.Message += strings.Repeat("x", 32000)
			}
			s.posts[target.ID], s.posts[deleted.ID] = target, deleted
			env, body, err := buildJoined(b, t.Context(), k, mattermost.Channel{ID: k.Channel, Type: "O"}, []mattermost.Post{root, trigger}, Snapshot{}, true, time.Unix(10, 0))
			if tc.oversized {
				if err == nil || err.Error() != "input_too_large" {
					t.Fatal("mandatory input was cut", err)
				}
				return
			}
			if err != nil || !strings.Contains(body, trigger.Message) || strings.Contains(body, root.Message) || strings.Contains(body, "DELETED") || strings.Contains(body, "[Linked post "+id(81)) {
				t.Fatal("wrong request or scope", err)
			}
			if tc.protected || tc.disabled {
				if len(env.Request.Files) > 0 || s.threads != 0 || strings.Contains(body, "EXACT") || strings.Contains(body, "[Linked post") {
					t.Fatal("unexpected expansion")
				}
				return
			}
			if !strings.Contains(body, "EXACT") || len(env.Request.Files) != 1 || env.Request.Files[0].FileID != target.FileIDs[0] || strings.Count(body, ": unavailable]") != 2 {
				t.Fatal("oversized root displaced a permitted reference or missing links were not reported")
			}
		})
	}
}

func TestCurrentLinksBeforeHistory(t *testing.T) {
	const url = "https://chat.example.com/team/pl/"
	for _, tc := range []struct {
		name          string
		limit, budget int
		batch         bool
	}{
		{"five links in restored root", 5, 1200, false},
		{"one allowed link", 1, 1200, false},
		{"two messages with a repeated link", 2, 10000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, k, s := builder(t)
			b.Workflow.InitialContextTokens = tc.budget
			b.Workflow.Links.MaxLinks = tc.limit
			b.Workflow.MessageBatchWindow = config.Duration(time.Second)
			root := mattermost.Post{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: "Original terms: VAT " + strings.Repeat("x", 4200)}
			for i := range 5 {
				old := mattermost.Post{ID: id(100 + i), ChannelID: k.Channel, UserID: id(3), CreateAt: 800, Message: "Old rate", FileIDs: []string{id(200 + i)}}
				s.posts[old.ID] = old
				root.Message += " " + url + old.ID
			}
			rate := mattermost.Post{ID: id(80), ChannelID: k.Channel, UserID: id(3), CreateAt: 1600, Message: "Current rate", FileIDs: []string{id(81)}}
			question := mattermost.Post{ID: id(8), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2000, Message: "@orpheus use " + url + rate.ID, FileIDs: []string{id(82)}}
			s.posts[rate.ID] = rate
			posts := []mattermost.Post{root, question}
			if tc.batch {
				extra := mattermost.Post{ID: id(90), ChannelID: k.Channel, UserID: id(3), CreateAt: 1700, Message: "New region", FileIDs: []string{id(91)}}
				s.posts[extra.ID] = extra
				posts = append(posts, mattermost.Post{ID: id(9), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2100, Message: "@orpheus compare " + url + rate.ID + " " + url + extra.ID})
			}
			for _, p := range posts {
				s.posts[p.ID] = p
			}
			env, body, err := buildJoined(b, t.Context(), k, mattermost.Channel{ID: k.Channel, Type: "O"}, posts, Snapshot{}, true, time.Unix(10, 0))
			if err != nil {
				t.Fatal(err)
			}
			if len(env.TriggerIDs) != len(posts)-1 || env.Anchor != question.ID || !strings.Contains(body, root.Message) || strings.Count(body, rate.Message) != 1 {
				t.Fatal("lost the original terms, the current request or its linked rate")
			}
			if s.threads != tc.limit || len(env.Request.Files) != tc.limit+1 || strings.Count(body, "Old rate") != tc.limit-len(env.TriggerIDs) {
				t.Fatalf("unexpected link budget: threads=%d files=%d", s.threads, len(env.Request.Files))
			}
			want := map[string]string{id(81): rate.ID, id(82): question.ID}
			if tc.batch {
				want[id(91)] = id(90)
			}
			for _, f := range env.Request.Files {
				if origin, ok := want[f.FileID]; ok && f.PostID == origin {
					delete(want, f.FileID)
				}
			}
			if len(want) != 0 {
				t.Fatal("missing or misbound files", want)
			}
		})
	}
}

func TestCurrentAttachmentBudget(t *testing.T) {
	const url = "https://chat.example.com/team/pl/"
	for _, tc := range []struct {
		name       string
		tokens     int
		sameThread bool
	}{
		{"restored root", 256, false},
		{"full thread", 10000, false},
		{"target already in main thread", 10000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, k, s := builder(t)
			b.Workflow.InitialContextTokens = tc.tokens
			b.Workflow.Files.MaxBatchBytes = 6 // Two current files of three bytes each.
			b.Workflow.Files.MaxPerPost = 1
			root := mattermost.Post{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: "First terms", FileIDs: []string{id(10)}}
			other := mattermost.Post{ID: id(20), ChannelID: id(7), UserID: id(3), CreateAt: 1100, Message: "Earlier", FileIDs: []string{id(21)}}
			target := mattermost.Post{ID: id(23), RootID: other.ID, ChannelID: other.ChannelID, UserID: id(3), CreateAt: 1200, Message: "Current tariff", FileIDs: []string{id(24)}}
			ask := mattermost.Post{ID: id(30), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2000, Message: "@orpheus now " + url + target.ID, FileIDs: []string{id(31), id(32)}}
			posts := []mattermost.Post{root}
			if tc.sameThread {
				target.RootID, target.ChannelID = k.Root, k.Channel
				posts = append(posts, target)
			}
			posts = append(posts, ask)
			for _, p := range []mattermost.Post{root, other, target, ask} {
				s.posts[p.ID] = p
			}
			e, msgs, err := b.BuildMessages(t.Context(), k, mattermost.Channel{ID: k.Channel, Type: "O"}, posts, Snapshot{}, true, time.Unix(10, 0))
			if err != nil {
				t.Fatal(err)
			}
			files := e.Request.Files
			if len(files) < 4 || files[0].FileID != id(31) || files[0].Status != "" ||
				files[1].FileID != id(32) || files[1].Status != "file_limit_exceeded" ||
				files[2].FileID != id(24) || files[2].PostID != target.ID || files[2].Status != "" ||
				files[3].FileID != id(10) || files[0].Size+files[2].Size != e.Request.Limits.MaxBatchBytes {
				t.Fatalf("wrong file order or per-post limits: %+v", files)
			}
			if msgs[len(msgs)-1].PostID != ask.ID || len(e.TriggerIDs) != 1 || e.Anchor != ask.ID {
				t.Fatal("file priority changed the request")
			}
		})
	}
}

func TestCurrentLinkEncodedBudget(t *testing.T) {
	const url = "https://chat.example.com/team/pl/"
	for _, tc := range []struct {
		name, root, extra     string
		keepRoot, extraDirect bool
	}{
		{"fits above estimate", strings.Repeat("x", 10400), "", true, false},
		{"drop root before direct link", strings.Repeat("x", 13000), "", false, false},
		{"escaping overflows", strings.Repeat("<", 2300), "", false, false},
		{"unusable first target", strings.Repeat("x", 4200), strings.Repeat("<", 3000), true, true},
		{"history link competes with root", strings.Repeat("x", 4200), strings.Repeat("<", 2000), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, k, s := builder(t)
			b.Config.MaxRequestBytes = 20000
			b.Workflow.InitialContextTokens = 1200
			root := mattermost.Post{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: "Original terms " + tc.root}
			rate := mattermost.Post{ID: id(23), ChannelID: id(20), UserID: id(3), CreateAt: 1100, Message: "Current tariff", FileIDs: []string{id(24)}}
			ask := mattermost.Post{ID: id(30), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2000, Message: "@orpheus now ", FileIDs: []string{id(31)}}
			if tc.extra != "" {
				huge := mattermost.Post{ID: id(41), ChannelID: id(20), UserID: id(3), CreateAt: 1050, Message: tc.extra, FileIDs: []string{id(42)}}
				s.posts[huge.ID] = huge
				if tc.extraDirect {
					ask.Message += url + huge.ID + " "
				} else {
					root.Message += " " + url + huge.ID
				}
			}
			ask.Message += url + rate.ID
			for _, p := range []mattermost.Post{root, rate, ask} {
				s.posts[p.ID] = p
			}
			e, msgs, err := b.BuildMessages(t.Context(), k, mattermost.Channel{ID: k.Channel, Type: "O"}, []mattermost.Post{root, ask}, Snapshot{}, true, time.Unix(10, 0))
			if err != nil {
				t.Fatal(err)
			}
			fit, err := FitsInput(msgs, e, b.Config.MaxRequestBytes)
			if err != nil || !fit || len(e.Request.Files) != 2 || e.Request.Files[0].FileID != id(31) || e.Request.Files[1].FileID != id(24) {
				t.Fatalf("missing current files or oversized input: fit=%v files=%v err=%v", fit, e.Request.Files, err)
			}
			var body string
			for _, m := range msgs {
				body += m.Text
			}
			if tc.extraDirect && !strings.Contains(body, "context_limit_exceeded") {
				t.Fatal("missing notice for oversized direct target")
			}
			if strings.Contains(body, root.Message) != tc.keepRoot || strings.Count(body, rate.Message) != 1 || strings.Count(body, ask.Message) != 1 || msgs[len(msgs)-1].PostID != ask.ID {
				t.Fatal("wrong root, target or order")
			}
		})
	}
}

func TestCurrentLinkMessageCount(t *testing.T) {
	b, k, s := builder(t)
	b.Workflow.MessageBatchWindow = config.Duration(time.Second)
	b.Workflow.InitialContextTokens = 1200
	b.Config.MaxRequestBytes = 1 << 20
	root := mattermost.Post{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: "Original", FileIDs: []string{id(10)}}
	target := mattermost.Post{ID: id(23), ChannelID: id(20), UserID: id(3), CreateAt: 1100, Message: "Current tariff", FileIDs: []string{id(24)}}
	s.posts[root.ID], s.posts[target.ID] = root, target
	posts := []mattermost.Post{root}
	for i := range maxInputMessages - 1 {
		post := mattermost.Post{ID: id(1000 + i), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2000 + int64(i), Message: "@orpheus follow-up"}
		if i == 0 {
			post.Message += " https://chat.example.com/team/pl/" + target.ID
			post.FileIDs = []string{id(31)}
		}
		s.posts[post.ID] = post
		posts = append(posts, post)
	}
	e, msgs, err := b.BuildMessages(t.Context(), k, mattermost.Channel{ID: k.Channel, Type: "O"}, posts, Snapshot{}, true, time.Unix(10, 0))
	if err != nil || len(msgs) != maxInputMessages || len(e.TriggerIDs) != len(posts)-1 || msgs[0].PostID != target.ID || msgs[len(msgs)-1].PostID != posts[len(posts)-1].ID {
		t.Fatalf("lost current input at the message limit: messages=%d triggers=%d err=%v", len(msgs), len(e.TriggerIDs), err)
	}
	if len(e.Request.Files) != 2 || e.Request.Files[0].FileID != id(31) || e.Request.Files[1].FileID != id(24) ||
		len(e.ContextIDs) != 0 || len(e.Versions) != len(msgs) {
		t.Fatal("omitted root still present in metadata, or current file lost")
	}
}

func TestCurrentLinkManifestLimit(t *testing.T) {
	b, k, s := builder(t)
	b.Workflow.InitialContextTokens = 1200
	b.Workflow.Files.MaxPerPost = 80
	b.Config.MaxRequestBytes = 1 << 20
	root := mattermost.Post{ID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 1000, Message: "Original"}
	rate := mattermost.Post{ID: id(23), ChannelID: id(20), UserID: id(3), CreateAt: 1100, Message: "Current tariff"}
	ask := mattermost.Post{ID: id(30), RootID: k.Root, ChannelID: k.Channel, UserID: id(3), CreateAt: 2000, Message: "@orpheus now https://chat.example.com/team/pl/" + rate.ID}
	for i := range b.Workflow.Files.MaxPerPost {
		ask.FileIDs = append(ask.FileIDs, id(3000+i))
		root.FileIDs = append(root.FileIDs, id(1000+i))
		rate.FileIDs = append(rate.FileIDs, id(2000+i))
	}
	for _, p := range []mattermost.Post{root, rate, ask} {
		s.posts[p.ID] = p
	}
	e, msgs, err := b.BuildMessages(t.Context(), k, mattermost.Channel{ID: k.Channel, Type: "O"}, []mattermost.Post{root, ask}, Snapshot{}, true, time.Unix(10, 0))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(e.Request)
	if err != nil || len(raw) >= 60<<10 || len(e.Request.Files) != len(ask.FileIDs)+len(rate.FileIDs) || len(e.Versions) != 2 || len(e.ContextIDs) != 0 || len(msgs) < 2 {
		t.Fatalf("unexpected manifest: %d bytes, %d files, %d posts", len(raw), len(e.Request.Files), len(e.Versions))
	}
	for i, f := range e.Request.Files[:len(ask.FileIDs)] {
		if f.PostID != ask.ID || f.FileID != ask.FileIDs[i] || f.Status != "" {
			t.Fatal("missing or reordered question file", i)
		}
	}
	for i, f := range e.Request.Files[len(ask.FileIDs):] {
		if f.PostID != rate.ID || f.FileID != rate.FileIDs[i] || f.Status != "" {
			t.Fatal("missing or reordered target file", i)
		}
	}
}
