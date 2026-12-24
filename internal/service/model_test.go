package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	api "github.com/orpheus-agents/orpheus/client"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
)

func TestSettingsForNewThread(t *testing.T) {
	settings := map[string]mattermost.ModelSetting{"a": {At: 10, Base: "bot", Profile: "bot--fast"}, "b": {At: 20, Base: "bot", Profile: "bot--slow"}, "c": {At: 30, Base: "other", Profile: "other--default"}}
	for _, tc := range []struct {
		at     int64
		want   string
		chosen bool
	}{{9, "bot", false}, {15, "bot--fast", true}, {30, "bot--slow", true}} {
		if got, chosen := selectedChatModel(settings, "bot", tc.at, "z"); got != tc.want || chosen != tc.chosen {
			t.Fatalf("%d: %s", tc.at, got)
		}
	}
}
func TestModelCommandIsAddressed(t *testing.T) {
	ch := mattermost.Channel{ID: "c", Type: "O"}
	bot := mattermost.User{Username: "mark", ID: "b"}
	for _, tc := range []struct {
		text string
		want bool
	}{{"@mark /model", true}, {"@mark /model beta high", true}, {"@someone /model", false}, {"/model beta high", false}, {"please @mark /model", false}} {
		post := mattermost.Post{ChannelID: "c", UserID: "u", Message: tc.text}
		if _, ok := modelArgs(post, ch, bot); ok != tc.want {
			t.Fatal(tc.text)
		}
	}
}

type modelSource struct {
	*fakeSource
	admin    bool
	settings map[string]mattermost.ModelSetting
	writes   int
}

func (s *modelSource) ChatAdmin(context.Context, mattermost.Channel, mattermost.User) (bool, error) {
	return s.admin, nil
}
func (s *modelSource) ModelSettings(context.Context, string, string) (map[string]mattermost.ModelSetting, error) {
	return s.settings, nil
}
func (s *modelSource) SaveModelSetting(_ context.Context, _, _, post string, setting mattermost.ModelSetting) error {
	s.settings[post] = setting
	s.writes++
	return nil
}

type modelAPI struct {
	*fakeAPI
	base string
}

func (a modelAPI) Profiles(context.Context) ([]api.Profile, error) {
	return []api.Profile{{Name: a.base + "--fast", Model: new("fast"), Codex: api.CodexProfile{Effort: new(api.CodexProfileEffortLow)}}}, nil
}
func TestAdminCommandReceiptsAndNextThread(t *testing.T) {
	for _, admin := range []bool{false, true} {
		e, core, source, _, key := fixture(t)
		w := e.Config.Workflows[0]
		mm := &modelSource{fakeSource: source, admin: admin, settings: map[string]mattermost.ModelSetting{}}
		e.MM = mm
		e.API = modelAPI{core, w.Profile}
		ch := mattermost.Channel{ID: key.Channel, Type: "O"}
		root := source.posts[0]
		source.posts[0].Message = "@orpheus /model fast low"
		for range 2 {
			if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
				t.Fatal(err)
			}
		}
		if source.calls != 1 || len(core.submitted) != 0 || (mm.writes == 1) != admin {
			t.Fatal(source.calls, mm.writes, core.submitted)
		}
		key.Root = "00000000000000000000000033"
		root.ID = key.Root
		root.CreateAt++
		source.posts = []mattermost.Post{root}
		if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
			t.Fatal(err)
		}
		want := w.Profile
		if admin {
			want += "--fast"
		}
		if len(core.submitted) != 1 || core.submitted[0].Workflow.Profile != want {
			t.Fatalf("wanted %q, received %+v", want, core.submitted)
		}
	}
}

type verifiedCatalog struct {
	*accessAPI
	base string
}

func (a verifiedCatalog) Profiles(context.Context) ([]api.Profile, error) {
	return []api.Profile{{Name: a.base + "--five", Model: new("gpt-5.9")}, {Name: a.base + "--six", Model: new("gpt-6.0")}, {Name: a.base + "--new", Model: new("gpt-6.2")}}, nil
}

func TestParticipantModelsRequireConfirmedAudience(t *testing.T) {
	corporateDirectory(t)
	e, core, mm, _, key, w := protectedFixture(t)
	e.SourceID = key.Source
	w.ParticipantRouting = true
	w.ParticipantModels = true
	w.PrivateChannels = true
	w.AgentID = "assistant"
	w.Access.VerifyAccountCards = true
	w.Access.ScopeContext = map[string]any{"agent_id": "assistant", "policy_space_id": "assistant-test"}
	mm.channel.Shared = mattermost.LocalChannel
	e.API = verifiedCatalog{core, w.Profile}
	store := &modelSource{fakeSource: mm.fakeSource, settings: map[string]mattermost.ModelSetting{}}
	post := mm.posts[0]
	reply, err := e.modelReply(t.Context(), store, w, mm.channel, post, nil)
	if err != nil || store.writes != 0 || strings.Contains(reply, "gpt-5.9") || !strings.Contains(reply, "gpt-6.0") {
		t.Fatal(reply, err)
	}
	reply, err = e.modelReply(t.Context(), store, w, mm.channel, post, []string{"gpt-5.9", "default"})
	if strings.Contains(reply, "gpt-5.9") {
		t.Fatal(reply)
	}
	if err != nil || store.writes != 1 {
		t.Fatal(store.writes, err)
	}
	mm.fail = true
	if reply, err = e.modelReply(t.Context(), store, w, mm.channel, post, nil); err != nil || reply != unavailableSelection || store.writes != 1 {
		t.Fatal("accepted after failed roster check")
	}
}

type participantModelSource struct {
	*accessSource
	chatModels
}

func TestModelInExistingParticipantThread(t *testing.T) {
	for _, agent := range []string{"devkord", "mark", "counsel", "finance", "cxassist"} {
		t.Run(agent, func(t *testing.T) {
			e, core, mm, key, w := participantFollowUpFor(t, true, agent)
			w.ParticipantModels = true
			base := w.Profile
			prefs := &modelSource{fakeSource: mm.fakeSource, settings: map[string]mattermost.ModelSetting{}}
			e.MM = participantModelSource{mm, prefs}
			e.API = verifiedCatalog{core, base}
			prior := core.snapshot.Sessions[0]
			follow := mm.posts[len(mm.posts)-1]
			mm.posts = mm.posts[:len(mm.posts)-1]
			command := func(id, text string, at int64) string {
				t.Helper()
				appendAccessPost(mm, key, strings.Repeat(id, 26), mm.audience[1], "@orpheus /model"+text, at)
				if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
					t.Fatal(err)
				}
				if len(core.attempts) != 1 || mm.posts[len(mm.posts)-1].UserID != e.Bot.ID {
					t.Fatal("command created a run or was not answered")
				}
				return mm.posts[len(mm.posts)-1].Message
			}
			hint := command("c", "", 2400)
			if strings.Contains(hint, "gpt-5.9") || !strings.Contains(hint, "gpt-6.0") || !strings.Contains(hint, "gpt-6.2") {
				t.Fatal(hint)
			}
			command("d", " gpt-6.2 default", 3000)
			if prefs.writes != 1 {
				t.Fatal("choice not saved exactly once")
			}
			// Recreate the engine around the saved preferences and the same thread.
			e = &Engine{Config: e.Config, MM: e.MM, API: e.API, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID}
			prefs.settings["future"] = mattermost.ModelSetting{At: follow.CreateAt + 1, Base: base, Profile: base + "--six"}
			mm.posts = append(mm.posts, follow)
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
				t.Fatal(err)
			}
			if len(core.attempts) != 2 || len(core.snapshot.Sessions) != 1 || prefs.writes != 1 {
				t.Fatal("lost history or repeated a command", len(core.attempts), prefs.writes)
			}
			next := core.attempts[1]
			if next.Session != prior.ID || next.Run != "" || next.Predecessor != prior.Latest().ID ||
				next.Workflow.Profile != base+"--new" || w.Profile != base ||
				next.Envelope.ModelProfile == nil || *next.Envelope.ModelProfile != base+"--new" {
				t.Fatal("expected new model on the original thread", next.Workflow.Profile, next.Session)
			}
			if next.Envelope.AccessContext.InvocationID == core.attempts[0].Envelope.AccessContext.InvocationID ||
				!slices.Equal(next.Envelope.AccessProof.AudienceSubjects, core.attempts[0].Envelope.AccessProof.AudienceSubjects) ||
				!slices.Equal(next.Workflow.Services, core.attempts[0].Workflow.Services) {
				t.Fatal("wrong authority or audience")
			}
			req := next.Envelope.Request
			if next.Envelope.ContextStart == nil || next.Envelope.ContextStart.PostID != key.Root ||
				req.PreviousIndex == "" || len(req.Files) != 2 || req.Files[0].FileID != follow.FileIDs[0] ||
				req.Files[1].FileID != mm.posts[0].FileIDs[0] || next.Envelope.FileScripts == nil ||
				strings.Contains(joinedInput(next.Messages), "/model") {
				t.Fatal("thread history or attachments changed")
			}
		})
	}
}

func TestModelOverrideRequiresParticipantChoice(t *testing.T) {
	for _, tc := range []struct {
		name, profile     string
		enabled, override bool
	}{
		{"no preference", "", true, false},
		{"different profile family", "other--fast", true, false},
		{"administrator setting for new threads", "default--new", false, false},
		{"explicit return to base", "default", true, true},
		{"selected variant", "default--new", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, core, mm, key, w := participantFollowUp(t, false)
			w.ParticipantModels = tc.enabled
			core.snapshot.Sessions[0].Profile = w.Profile + "--old"
			prefs := &modelSource{fakeSource: mm.fakeSource, settings: map[string]mattermost.ModelSetting{}}
			if tc.profile != "" {
				prefs.settings["choice"] = mattermost.ModelSetting{At: 3000, Base: w.Profile, Profile: tc.profile}
			}
			e.MM = participantModelSource{mm, prefs}
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
				t.Fatal(err)
			}
			if len(core.attempts) != 2 || len(core.snapshot.Sessions) != 1 || core.attempts[1].Session != core.snapshot.Sessions[0].ID {
				t.Fatal("unexpected session change")
			}
			got := core.attempts[1].Envelope.ModelProfile
			if (got != nil) != tc.override || got != nil && *got != tc.profile {
				t.Fatal("wrong override for existing chat")
			}
		})
	}
}

func TestIncompatibleModelAllowsReselectionWithoutReplay(t *testing.T) {
	for _, agent := range []string{"devkord", "mark", "counsel", "finance", "cxassist"} {
		t.Run(agent, func(t *testing.T) {
			e, core, mm, key, w := participantFollowUpFor(t, false, agent)
			w.ParticipantModels = true
			prefs := &modelSource{fakeSource: mm.fakeSource, settings: map[string]mattermost.ModelSetting{
				"prior": {At: 3000, Base: w.Profile, Profile: w.Profile + "--new"},
			}}
			e.MM = participantModelSource{mm, prefs}
			e.API = verifiedCatalog{core, w.Profile}
			trace := captureTrace(t, e)
			follow := mm.posts[len(mm.posts)-1]
			poll := func() error { return e.Thread(t.Context(), w, key, mm.channel, true) }
			const code = "incompatible_model_profile"
			refusal := &orpheus.Error{Status: 422, Code: code}
			core.failure = refusal
			first := poll()
			replies := mm.calls
			notice := mm.posts[len(mm.posts)-1].Message
			if len(core.attempts) != 2 || core.attempts[1].Envelope.ModelProfile == nil || *core.attempts[1].Envelope.ModelProfile != w.Profile+"--new" {
				t.Fatal("expected a continuation with the saved model")
			}
			appendAccessPost(mm, key, strings.Repeat("c", 26), mm.audience[1], "@orpheus /model gpt-6.0 default", 5000)
			core.failure = refusal
			second := poll()
			core.failure = nil
			if first != nil || second != nil || len(core.attempts) != 2 || len(core.submitted) != 1 || prefs.writes != 1 || mm.calls != replies+1 {
				t.Fatalf("refusal=%v selection=%v attempts after initial run=%d saved choices=%d command replies=%d", first, second, len(core.attempts)-1, prefs.writes, mm.calls-replies)
			}
			trace.one(t, follow.ID, "run", "failed", code)
			if !strings.Contains(notice, "/model") || !strings.Contains(mm.posts[len(mm.posts)-1].Message, "gpt-6.0") {
				t.Fatal("missing recovery guidance or selection confirmation")
			}
			// A fresh receiver must recover the refusal from the thread.
			e = &Engine{Config: e.Config, MM: e.MM, API: e.API, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID}
			if err := poll(); err != nil || len(core.attempts) != 2 || prefs.writes != 1 || mm.calls != replies+1 {
				t.Fatal("replayed rejected input or command after restart", err)
			}
			next := strings.Repeat("n", 26)
			file := strings.Repeat("v", 26)
			appendAccessPost(mm, key, next, mm.audience[1], "@orpheus new question", 6000, file)
			if err := poll(); err != nil || len(core.attempts) != 3 || len(core.submitted) != 2 {
				t.Fatal("new question was not accepted exactly once", err)
			}
			got := core.submitted[1]
			if got.Session != core.snapshot.Sessions[0].ID || got.Envelope.ModelProfile == nil || *got.Envelope.ModelProfile != w.Profile+"--six" ||
				!slices.Equal(got.Envelope.TriggerIDs, []string{next}) || strings.Contains(joinedInput(got.Messages), follow.Message) {
				t.Fatal("wrong session, model or input after reselection")
			}
			files := got.Envelope.Request.Files
			if len(files) != 2 || files[0].FileID != file || files[0].PostID != next || files[1].FileID != mm.posts[0].FileIDs[0] {
				t.Fatal("expected only the new attachment and the previously admitted one")
			}
			if !slices.ContainsFunc(mm.posts, func(post mattermost.Post) bool {
				return conversation.PostVersion(post) == conversation.PostVersion(follow) && post.DeleteAt == 0
			}) {
				t.Fatal("original question or its attachment disappeared from Mattermost")
			}
		})
	}
}

func withSelectedModel(mm *accessSource, base string) participantModelSource {
	return participantModelSource{mm, &modelSource{fakeSource: mm.fakeSource, settings: map[string]mattermost.ModelSetting{
		"prior": {At: 3000, Base: base, Profile: base + "--new"},
	}}}
}

type missingModelNotice struct {
	participantModelSource
	core    *accessAPI
	failure string
}

func (m missingModelNotice) Thread(ctx context.Context, root string) ([]mattermost.Post, error) {
	if m.failure == "thread read" && len(m.core.attempts) == 2 {
		return nil, errors.New("thread unavailable after rejection")
	}
	return m.accessSource.Thread(ctx, root)
}

func (m missingModelNotice) Create(ctx context.Context, post mattermost.CreatePost) (mattermost.Post, error) {
	if !strings.Contains(post.Message, "/model") {
		return m.accessSource.Create(ctx, post)
	}
	if m.failure == "lost reply" {
		return (&lostNoticeResponse{accessSource: m.accessSource}).Create(ctx, post)
	}
	return mattermost.Post{}, errors.New("notice not posted")
}

func TestIncompatibleModelRetriesOnlyNotice(t *testing.T) {
	for _, agent := range []string{"devkord", "mark", "counsel", "finance", "cxassist"} {
		t.Run(agent, func(t *testing.T) { testModelNoticeFailures(t, agent) })
	}
}

func testModelNoticeFailures(t *testing.T, agent string) {
	t.Helper()
	for _, failure := range []string{"thread read", "create", "lost reply", "file update", "workflow changed"} {
		t.Run(failure, func(t *testing.T) {
			e, core, mm, key, w := participantFollowUpFor(t, failure == "file update", agent)
			w.ParticipantModels = true
			follow := mm.posts[len(mm.posts)-1]
			source := withSelectedModel(mm, w.Profile)
			e.MM = missingModelNotice{source, core, failure}
			core.failure = &orpheus.Error{Status: 422, Code: "incompatible_model_profile"}
			poll := func() error { return e.Thread(t.Context(), w, key, mm.channel, true) }
			if err := poll(); err == nil || len(core.attempts) != 2 || len(core.submitted) != 1 {
				t.Fatal("expected a definitive refusal followed by an unconfirmed notice", err)
			}
			if got := core.attempts[1]; got.Session != core.snapshot.Sessions[0].ID || got.Envelope.ModelProfile == nil || *got.Envelope.ModelProfile != w.Profile+"--new" {
				t.Fatal("missing model override in the existing session")
			}
			if failure == "workflow changed" {
				w.EffectiveRevision += "-updated"
			}
			// A new input can arrive before the first notice is confirmed.
			next, file := strings.Repeat("n", 26), strings.Repeat("v", 26)
			appendAccessPost(mm, key, next, mm.audience[1], "@orpheus new question", 6000, file)
			e.MM = source
			for range 2 {
				if err := poll(); err != nil {
					t.Fatal(err)
				}
			}
			notices := 0
			for _, post := range mm.posts {
				if post.UserID == e.Bot.ID && strings.Contains(post.Message, "/model") {
					notices++
				}
			}
			if len(core.attempts) != 3 || len(core.submitted) != 2 || notices != 1 ||
				!slices.Equal(core.attempts[2].Envelope.TriggerIDs, []string{next}) {
				t.Fatalf("attempts after initial run=%d, rejected question resubmitted=%t, notices=%d", len(core.attempts)-1,
					len(core.attempts) > 2 && slices.Contains(core.attempts[2].Envelope.TriggerIDs, follow.ID), notices)
			}
			got := core.submitted[1]
			files := got.Envelope.Request.Files
			if strings.Contains(joinedInput(got.Messages), follow.Message) || len(files) == 0 || files[0].FileID != file || files[0].PostID != next {
				t.Fatal("replayed refused text or lost the new file")
			}
		})
	}
}

func TestIncompatibleModelAllowsEditedQuestionWithOriginalFile(t *testing.T) {
	e, core, mm, key, w := participantFollowUp(t, false)
	w.ParticipantModels = true
	idx := len(mm.posts) - 1
	original := mm.posts[idx]
	core.failure = &orpheus.Error{Status: 422, Code: "incompatible_model_profile"}
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	mm.posts[idx].EditAt = 6000
	mm.posts[idx].Message = "@orpheus corrected question"
	for range 2 {
		if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(core.attempts) != 3 || len(core.submitted) != 2 {
		t.Fatal("expected only the edited version to be accepted once")
	}
	got := core.submitted[1]
	files := got.Envelope.Request.Files
	if !strings.Contains(joinedInput(got.Messages), "corrected question") || len(files) != 2 ||
		files[0].PostID != original.ID || files[0].FileID != original.FileIDs[0] || files[1].FileID != mm.posts[0].FileIDs[0] {
		t.Fatal("edited input lost the original file or previously admitted attachment")
	}
}
