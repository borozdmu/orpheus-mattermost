package service

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

// Same group, different authors, within a single batch window. A lost
// submission response must not transfer the old input to the new author.
func TestIndependentMentionAfterDeparture(t *testing.T) {
	e, core, mm, _, key, _ := protectedFixture(t)
	skillDirectory(t)
	w := skillWorkflow(t, "counsel", "original", "", "", mm)
	e.SourceID = w.Mattermost.Source(e.Bot.ID)
	key.Source, key.Workflow = e.SourceID, w.ID
	other := strings.Repeat("n", 26)
	mm.audience = []string{mm.bot, other}
	mm.posts[0].FileIDs = []string{strings.Repeat("f", 26)}
	id := strings.Repeat("k", 26)
	appendAccessPost(mm, key, id, other, "@orpheus independent", mm.posts[0].CreateAt+1)
	core.lost = true
	err := e.Thread(t.Context(), w, key, mm.channel, true)
	if err == nil || err.Error() != "lost response" || len(core.submitted) != 1 {
		t.Fatal("expected acceptance despite lost response", err)
	}
	accepted := core.submitted[0]
	if accepted.Envelope.Anchor != id || len(accepted.Envelope.TriggerIDs) != 1 || len(accepted.Envelope.Request.Files) != 0 || mm.fileReads != 0 || strings.Contains(joinedInput(accepted.Messages), "ORIGINAL_REQUEST_BODY") {
		t.Fatal("wrong trigger, leaked text or file")
	}
	core.snapshot.Sessions[0].ExternalKey = key.External()
	next := &Engine{Config: e.Config, MM: e.MM, API: core, Bot: e.Bot, Sandbox: e.Sandbox, SourceID: e.SourceID}
	if err = next.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.attempts) != 1 {
		t.Fatal("replayed accepted request", err)
	}
}

func TestIndependentAdmissionCapacity(t *testing.T) {
	e, core, mm, _, key, _ := protectedFixture(t)
	skillDirectory(t)
	w := skillWorkflow(t, "counsel", "original", "", "", mm)
	w.MaxConcurrentRuns = 1
	e.SourceID = w.Mattermost.Source(e.Bot.ID)
	key.Source, key.Workflow = e.SourceID, w.ID
	other := strings.Repeat("n", 26)
	mm.audience = append(mm.audience, other)
	mm.users = map[string]mattermost.User{other: {ID: other, IsBot: true}}
	r := observationRuntime(e, key)
	r.jobs[key].Retry = retry{}
	r.running = 1
	e.Reserve = r.reserve
	var wg sync.WaitGroup
	r.work(t.Context(), t.Context(), &wg, key, w, mm.channel, true)
	r.cfg = e.Config
	r.cfg.Workflows[0] = w
	r.channels = map[string]mattermost.Channel{key.Channel: mm.channel}
	if r.jobs[key].Retry.At.IsZero() {
		t.Fatal("missing initial retry")
	}
	newpost := mattermost.Post{ID: strings.Repeat("j", 26), RootID: key.Root, ChannelID: key.Channel, UserID: other, Message: "@orpheus independent", CreateAt: 10000}
	r.event(mattermost.Event{Post: newpost})
	if !r.jobs[key].Retry.At.IsZero() {
		t.Fatal("new explicit request blocked by prior retry")
	}
	another := key
	another.Root = strings.Repeat("u", 26)
	if len(core.attempts) != 0 || mm.calls != 0 || !r.reserve(another, w) || r.jobs[key] == nil || r.jobs[key].Retry.Permanent {
		t.Fatal("unconfirmed member occupied capacity or lost pending input")
	}
}

func TestIndependentModelWhilePending(t *testing.T) {
	e, core, mm, _, key, _ := protectedFixture(t)
	skillDirectory(t)
	w := skillWorkflow(t, "counsel", "original", "", "", mm)
	w.ParticipantModels = true
	e.SourceID = w.Mattermost.Source(e.Bot.ID)
	key.Source, key.Workflow = e.SourceID, w.ID
	prefs := &modelSource{fakeSource: mm.fakeSource, settings: map[string]mattermost.ModelSetting{}}
	e.MM = participantModelSource{mm, prefs}
	e.API = verifiedCatalog{core, w.Profile}
	other := strings.Repeat("n", 26)
	mm.audience = append(mm.audience, other)
	appendAccessPost(mm, key, strings.Repeat("k", 26), other, "@orpheus /model gpt-6.2 default", 8000)
	// A third member is unconfirmed while the command author is a human.
	extra := strings.Repeat("x", 26)
	mm.audience = append(mm.audience, extra)
	mm.users = map[string]mattermost.User{extra: {ID: extra, IsBot: true}}
	_ = e.Thread(t.Context(), w, key, mm.channel, true)
	if mm.calls != 0 || prefs.writes != 0 || len(core.attempts) != 0 {
		t.Fatal("posted or applied while unconfirmed")
	}
	mm.audience = []string{mm.bot, other}
	for range 2 {
		e = &Engine{Config: e.Config, MM: e.MM, API: e.API, Bot: e.Bot, Sandbox: e.Sandbox, SourceID: e.SourceID}
		_ = e.Thread(t.Context(), w, key, mm.channel, true)
	}
	if mm.calls != 1 || prefs.writes != 1 || len(core.attempts) != 0 || mm.posts[2].Props["orpheus_model_command"] == nil {
		t.Fatal("model command blocked or repeated", mm.calls, prefs.writes, len(core.attempts))
	}
}

func TestIndependentVersionBoundToPendingPost(t *testing.T) {
	e, core, mm, _, key, _ := protectedFixture(t)
	skillDirectory(t)
	w := skillWorkflow(t, "counsel", "original", "", "", mm)
	e.SourceID = w.Mattermost.Source(e.Bot.ID)
	key.Source, key.Workflow = e.SourceID, w.ID
	original := mm.posts[0]
	other := strings.Repeat("n", 26)
	mm.audience = []string{mm.bot, other}
	appendAccessPost(mm, key, strings.Repeat("k", 26), other, "@orpheus independent", original.CreateAt+1)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.submitted) != 1 {
		t.Fatal(err)
	}
	core.snapshot.Sessions[0].ExternalKey = key.External()
	mm.audience = append(mm.audience, original.UserID)
	boundary := core.submitted[0].Envelope.ContextStart
	for _, change := range []string{"edit", "author", "files", "delete", "original"} {
		changed := original
		switch change {
		case "edit":
			changed.EditAt = 9999
			changed.Message += " edit"
		case "author":
			changed.UserID = other
		case "files":
			changed.FileIDs = []string{strings.Repeat("v", 26)}
		case "delete":
			changed.DeleteAt = 9999
		}
		builder := conversation.Builder{Source: mm, Config: e.Config, Workflow: w, Bot: e.Bot, ContextStart: boundary, TriggerOnly: true}
		posts, resumed, err := e.independentMentions(t.Context(), &builder, key, mm.channel, []mattermost.Post{changed, mm.posts[1]}, core.snapshot, "")
		if err != nil || resumed != (change == "original") {
			t.Fatal("version mismatch", change, err)
		}
		env, _, err := builder.BuildMessages(t.Context(), key, mm.channel, posts, core.snapshot, resumed, time.Now())
		if err != nil || resumed && (env.Anchor != original.ID || *env.ContextStart != *boundary) || !resumed && env.Anchor != "" {
			t.Fatal("history boundary moved", change, err)
		}
	}
}
