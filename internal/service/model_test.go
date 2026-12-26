package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	api "github.com/orpheus-agents/orpheus/client"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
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
	if strings.Contains(reply, "gpt-5.9") || !strings.Contains(reply, "следующего задания") || store.settings[post.ID].Reply != reply {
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

func modelRefusalFor(t *testing.T, attempt pending) api.ModelRefusal {
	t.Helper()
	env := attempt.Envelope
	refusal := api.ModelRefusal{
		RequestKey: uuid.MustParse(env.Key().Operation(env.Anchor, "run", attempt.Session, attempt.Predecessor)),
		Anchor:     env.Anchor, Revision: env.Revision, InputHash: attachments.Hash([]byte(joinedInput(attempt.Messages))),
	}
	for _, id := range env.TriggerIDs {
		i := slices.IndexFunc(env.Versions, func(v conversation.Version) bool { return v.ID == id })
		if i < 0 {
			t.Fatal("missing trigger version")
		}
		v := env.Versions[i]
		refusal.Versions = append(refusal.Versions, api.RefusedVersion{ID: id, EditAt: v.EditedAt, Sha256: v.Hash})
	}
	return refusal
}

func TestIncompatibleModelProcessLoss(t *testing.T) {
	for _, agent := range []string{"devkord", "mark", "counsel", "finance", "cxassist"} {
		for _, scenario := range []string{"no receipt", "file update", "lost reply", "late decision", "deleted sandbox", "changed revision", "changed post size"} {
			t.Run(agent+"/"+scenario, func(t *testing.T) {
				lateDecision := scenario == "late decision"
				if lateDecision {
					scenario = "lost reply"
				}
				update := scenario == "file update"
				e, core, mm, key, w := participantFollowUpFor(t, update, agent)
				w.ParticipantModels = true
				if scenario == "changed post size" {
					w.MaxPostChars = 64
				}
				source := withSelectedModel(mm, w.Profile)
				e.MM = missingModelNotice{source, core, scenario}
				core.failure = &orpheus.Error{Status: 422, Code: "incompatible_model_profile"}
				poll := func() error { return e.Thread(t.Context(), w, key, mm.channel, true) }
				if err := poll(); err == nil || len(core.attempts) != 2 || len(core.submitted) != 1 {
					t.Fatal("expected a model refusal and an unconfirmed notice", err)
				}
				first := core.attempts[1]
				env := first.Envelope
				s := &core.snapshot.Sessions[0]
				if first.Session != s.ID || env.ModelProfile == nil || *env.ModelProfile != w.Profile+"--new" ||
					(env.FileScripts != nil) != update || len(env.Request.Files) != 2 {
					t.Fatal("unexpected initial model change or file selection")
				}
				refusal := modelRefusalFor(t, first)
				s.ModelRefusals = &[]api.ModelRefusal{refusal}
				if update {
					*s.FileScriptAttempts = []api.FileScriptAttempt{{
						RequestKey: refusal.RequestKey, Anchor: env.Anchor,
						TriggerPostIds: slices.Clone(env.TriggerIDs), Status: api.FileScriptAttemptStatusFailed,
					}}
				}
				if scenario == "deleted sandbox" {
					s.SandboxState = "deleted"
				}
				if scenario == "changed revision" {
					w.EffectiveRevision += "-new"
				}
				id := rejectionID(env.Anchor, env.Revision, rejectionText("incompatible_model_profile"), refusal.InputHash)
				confirmed := func() bool {
					p := delivery.Publisher{Key: key, BotID: e.Bot.ID, Posts: mm.posts}
					return p.CompleteNotice("input_rejected", id) && p.Rejected(func(r delivery.Receipt) bool {
						return r.RunID == id && r.InputHash == refusal.InputHash && r.Revision == env.Revision
					})[env.Anchor]
				}
				if confirmed() != (scenario == "lost reply") {
					t.Fatal("unexpected notice persistence before restart")
				}
				// Drop all receiver state. The journal and the original Mattermost
				// posts must settle this input before any new admission.
				if lateDecision {
					appendAccessPost(mm, key, strings.Repeat("z", 26), mm.audience[1], "да "+uuid.NewString(), 5500)
				}
				before := mm.calls
				want := 1
				switch scenario {
				case "lost reply":
					want = 0
				case "changed post size":
					parts := delivery.Split(rejectionText("incompatible_model_profile"), w.MaxPostChars)
					if len(parts) != 1 {
						t.Fatal("model refusal must fit in one post even at the smallest supported size")
					}
					w.MaxPostChars = 12000
				}
				e = &Engine{Config: e.Config, MM: source, API: core, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID}
				for range 2 {
					if err := poll(); err != nil {
						t.Fatal(err)
					}
				}
				if len(core.attempts) != 2 || len(core.submitted) != 1 || !confirmed() || mm.calls-before != want {
					t.Fatalf("repeated Submit calls=%d, new runs=%d, new posts=%d, confirmed=%t", len(core.attempts)-2, len(core.submitted)-1, mm.calls-before, confirmed())
				}
				next, file := strings.Repeat("n", 26), strings.Repeat("v", 26)
				appendAccessPost(mm, key, next, mm.audience[1], "@orpheus independent", 6000, file)
				if err := poll(); err != nil || len(core.attempts) != 3 || len(core.submitted) != 2 {
					t.Fatal("independent question blocked", err)
				}
				got := core.submitted[1].Envelope
				if !slices.Equal(got.TriggerIDs, []string{next}) || got.AccessContext == nil || got.AccessContext.Assignment == nil ||
					got.AccessContext.InvocationID == env.AccessContext.InvocationID || len(got.Request.Files) == 0 || got.Request.Files[0].FileID != file {
					t.Fatal("wrong input, attachment or protected assignment")
				}
			})
		}
	}
}

func TestIncompatibleModelRefusalBinding(t *testing.T) {
	e, core, mm, key, w := participantFollowUp(t, false)
	v := conversation.PostVersion(mm.posts[len(mm.posts)-1])
	w.ParticipantModels = true
	e.MM = withSelectedModel(mm, w.Profile)
	core.failure = errors.New("lost Core reply")
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil || len(core.attempts) != 2 {
		t.Fatal("expected an unconfirmed submission", err)
	}
	s := core.snapshot.Sessions[0]
	s.SandboxState = "deleted"
	refusal := modelRefusalFor(t, core.attempts[1])
	s.ModelRefusals = &[]api.ModelRefusal{refusal}
	p := delivery.Publisher{MM: mm, Key: key, BotID: e.Bot.ID, Posts: mm.posts}
	snapshot := conversation.Snapshot{Sessions: []conversation.Session{s, {ID: uuid.NewString(), ExternalKey: key.External()}}}
	before := mm.calls
	foreign := key
	foreign.Root = strings.Repeat("x", 26)
	snapshot.Sessions[0].ExternalKey = foreign.External()
	if refused, err := e.recoverModelRefusals(t.Context(), w, &p, snapshot); err != nil || len(refused) != 0 || mm.calls != before {
		t.Fatal("foreign thread consumed input", err)
	}
	snapshot.Sessions[0].ExternalKey = key.External()
	(*s.ModelRefusals)[0].RequestKey = uuid.New()
	if refused, err := e.recoverModelRefusals(t.Context(), w, &p, snapshot); err != nil || len(refused) != 0 || mm.calls != before {
		t.Fatal("foreign request consumed input", err)
	}
	(*s.ModelRefusals)[0] = refusal
	if refused, err := e.recoverModelRefusals(t.Context(), w, &p, snapshot); err != nil || !refused[v] || mm.calls != before+1 {
		t.Fatal("refusal lost with the earlier sandbox", err)
	}
}

func TestIncompatibleModelLostCoreReplyBeforeBatchEdit(t *testing.T) {
	e, core, mm, key, w := participantFollowUp(t, false)
	w.ParticipantModels = true
	e.MM = withSelectedModel(mm, w.Profile)
	original := mm.posts[len(mm.posts)-1]
	second := strings.Repeat("t", 26)
	appendAccessPost(mm, key, second, original.UserID, "@orpheus second question", original.CreateAt, strings.Repeat("k", 26))
	index := len(mm.posts) - 1
	core.failure = errors.New("lost Core reply")
	poll := func() error { return e.Thread(t.Context(), w, key, mm.channel, true) }
	if err := poll(); err == nil || len(core.attempts) != 2 || len(core.attempts[1].Envelope.TriggerIDs) != 2 {
		t.Fatal("expected a frozen two-post submission", err)
	}
	refusal := modelRefusalFor(t, core.attempts[1])
	core.snapshot.Sessions[0].ModelRefusals = &[]api.ModelRefusal{refusal}
	// A replacement file changes the content hash even at the same edit time.
	file := strings.Repeat("v", 26)
	mm.posts[index].FileIDs = []string{file}
	if err := poll(); err != nil || len(core.attempts) != 3 || len(core.submitted) != 2 {
		t.Fatal("edited part of a refused batch was lost", err)
	}
	got := core.submitted[1]
	if !slices.Equal(got.Envelope.TriggerIDs, []string{second}) || strings.Contains(joinedInput(got.Messages), original.Message) ||
		len(got.Envelope.Request.Files) != 2 || got.Envelope.Request.Files[0].FileID != file || got.Envelope.Request.Files[1].PostID != key.Root {
		t.Fatal("replayed the unchanged post or lost the replacement or historical file")
	}
}

func TestIncompatibleModelNoticeRecoveryChecksAccess(t *testing.T) {
	e, core, mm, key, w := participantFollowUp(t, false)
	w.ParticipantModels = true
	source := withSelectedModel(mm, w.Profile)
	e.MM = missingModelNotice{source, core, "create"}
	core.failure = &orpheus.Error{Status: 422, Code: "incompatible_model_profile"}
	poll := func() error { return e.Thread(t.Context(), w, key, mm.channel, true) }
	if err := poll(); err == nil || len(core.attempts) != 2 {
		t.Fatal("expected unconfirmed refusal", err)
	}
	refusal := modelRefusalFor(t, core.attempts[1])
	s := &core.snapshot.Sessions[0]
	s.ModelRefusals = &[]api.ModelRefusal{refusal}
	before := mm.calls
	e = &Engine{Config: e.Config, MM: source, API: core, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID}
	mm.fail = true
	if err := poll(); err == nil || mm.calls != before || len(core.attempts) != 2 {
		t.Fatal("failed audience check did not stop publication or replay", err)
	}
	mm.fail = false
	e.MM = missingModelNotice{source, core, "create"}
	next := strings.Repeat("n", 26)
	appendAccessPost(mm, key, next, mm.audience[1], "@orpheus independent", 6000, strings.Repeat("v", 26))
	if err := poll(); err == nil || len(core.attempts) != 3 || len(core.submitted) != 2 ||
		!slices.Equal(core.submitted[1].Envelope.TriggerIDs, []string{next}) {
		t.Fatal("notice failure blocked independent input or replayed a refusal", err)
	}
	// The receipt now refers to an earlier run in the same session.
	e.MM = source
	if err := poll(); err != nil || len(core.attempts) != 3 {
		t.Fatal("old notice was not recoverable after a new run", err)
	}
	p := delivery.Publisher{Key: key, BotID: e.Bot.ID, Posts: mm.posts}
	if !p.CompleteNotice("input_rejected", rejectionID(refusal.Anchor, refusal.Revision, rejectionText("incompatible_model_profile"), refusal.InputHash)) {
		t.Fatal("old notice was lost after a new run")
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
	refusal := modelRefusalFor(t, core.attempts[1])
	core.snapshot.Sessions[0].ModelRefusals = &[]api.ModelRefusal{refusal}
	e = &Engine{Config: e.Config, MM: mm, API: core, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID}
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

func TestSkillRefusalRestart(t *testing.T) {
	for _, agent := range []string{"devkord", "mark", "counsel", "finance", "cxassist"} {
		for _, code := range []string{"session_unavailable", "file_script_attempt_conflict"} {
			for _, event := range []string{"read", "send", "lost reply", "already sent", "edited"} {
				t.Run(agent+"/"+code+"/"+event, func(t *testing.T) {
					testSkillRefusalRestart(t, agent, code, event)
				})
			}
		}
	}
}

func testSkillRefusalRestart(t *testing.T, agent, code, event string) {
	e, core, mm, key, w := skillFollowUp(t, agent)
	calls, index := mm.calls, len(mm.posts)-1
	e.MM = &skillNoticeFault{mm, core, event}
	core.failure = &orpheus.Error{Status: 409, Code: code}
	if event == "lost reply" || event == "edited" {
		core.failure = errors.New("lost core reply")
	}
	poll := func() error { return e.Thread(t.Context(), w, key, mm.channel, true) }
	if err := poll(); (err == nil) != (event == "already sent") || len(core.attempts) != 2 || len(core.submitted) != 1 {
		t.Fatal("expected one refused update", err)
	}
	attempt := core.attempts[1]
	if attempt.Envelope.FileScripts == nil || attempt.Envelope.AccessContext == nil || attempt.Envelope.AccessContext.Assignment == nil {
		t.Fatal("expected a protected skill update")
	}
	// Only the simulated Core supplies the reason. Drop all receiver state.
	r := modelRefusalFor(t, attempt)
	r.Reason = new(code)
	s := &core.snapshot.Sessions[0]
	s.ModelRefusals = &[]api.ModelRefusal{r}
	if code == "session_unavailable" {
		s.SandboxState = "deleted"
		s.FileScriptAttempts = &[]api.FileScriptAttempt{{RequestKey: r.RequestKey, Anchor: r.Anchor, TriggerPostIds: []string{r.Anchor}, Status: api.FileScriptAttemptStatusFailed}}
	}
	e = &Engine{Config: e.Config, MM: mm, API: core, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID}
	if event == "edited" {
		mm.posts[index].Message = "@orpheus corrected question"
		mm.posts[index].EditAt = 6000
		mm.posts[index].FileIDs = []string{strings.Repeat("z", 26)}
	} else {
		w = skillWorkflow(t, agent, "original", strings.Repeat("c", 64), "updated", mm)
	}
	for range 2 {
		if err := poll(); err != nil {
			t.Fatal(err)
		}
	}
	if event == "edited" {
		if mm.calls != calls || len(core.attempts) != 3 || len(core.submitted) != 2 {
			t.Fatal("edited question lost, replayed or given a stale notice")
		}
		got := core.submitted[1].Envelope
		if !slices.Equal(got.TriggerIDs, []string{r.Anchor}) || !strings.Contains(joinedInput(core.submitted[1].Messages), "corrected question") ||
			len(got.Request.Files) != 1 || got.Request.Files[0].FileID != mm.posts[index].FileIDs[0] ||
			got.AccessContext == nil || got.AccessContext.Assignment == nil || got.AccessContext.InvocationID != key.Invocation(r.Anchor) {
			t.Fatal("edit lost its text, replacement file or protected assignment")
		}
		return
	}
	p := delivery.Publisher{Key: key, BotID: e.Bot.ID, Posts: mm.posts}
	id := rejectionID(r.Anchor, r.Revision, rejectionText(code), r.InputHash)
	if len(core.attempts) != 2 || len(core.submitted) != 1 || mm.calls != calls+1 ||
		mm.posts[len(mm.posts)-1].Message != rejectionText(code) || !p.CompleteNotice("input_rejected", id) {
		t.Fatalf("want one %s notice without resubmission, got %q, notices=%d attempts=%d", code, mm.posts[len(mm.posts)-1].Message, mm.calls-calls, len(core.attempts))
	}
}

func TestSkillRefusalBinding(t *testing.T) {
	e, core, mm, key, w := skillFollowUp(t, "counsel")
	core.failure = errors.New("lost core reply")
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil || len(core.attempts) != 2 {
		t.Fatal("expected an unconfirmed update", err)
	}
	r := modelRefusalFor(t, core.attempts[1])
	r.Reason = new("session_unavailable")
	p := delivery.Publisher{MM: mm, Key: key, BotID: e.Bot.ID, Posts: mm.posts}
	v := conversation.PostVersion(mm.posts[len(mm.posts)-1])
	before := mm.calls
	check := func(record api.ModelRefusal, held, wantErr bool) {
		t.Helper()
		core.snapshot.Sessions[0].ModelRefusals = &[]api.ModelRefusal{record}
		refused, err := e.recoverModelRefusals(t.Context(), w, &p, core.snapshot)
		if refused[v] != held || (err != nil) != wantErr || mm.calls != before {
			t.Fatalf("unexpected recovery: held=%t notices=%d err=%v", refused[v], mm.calls-before, err)
		}
	}
	foreign := r
	other := key
	other.Workflow = "different"
	foreign.RequestKey = uuid.MustParse(other.Operation(r.Anchor, "run", core.attempts[1].Session, core.attempts[1].Predecessor))
	check(foreign, false, false)
	mm.fail = true
	check(r, true, true)
	mm.fail = false
	author := mm.audience[1]
	mm.audience[1] = strings.Repeat("n", 26)
	check(r, true, false)
	mm.audience[1] = author
	w.Access.VerifyAccountCards = false
	check(r, true, true)
	w.Access.VerifyAccountCards = true
	w.Access.BotID = strings.Repeat("x", 26)
	check(r, true, true)
	w.Access.BotID = e.Bot.ID
	unmarked := r
	unmarked.Revision, _, _ = strings.Cut(r.Revision, ":skills:")
	check(unmarked, true, false)
	unknown := r
	unknown.Reason = new("unknown")
	check(unknown, true, false)
	// An explicitly empty reason has the same meaning as an absent one.
	r.Reason = new("")
	core.snapshot.Sessions[0].ModelRefusals = &[]api.ModelRefusal{r}
	if refused, err := e.recoverModelRefusals(t.Context(), w, &p, core.snapshot); err != nil || !refused[v] ||
		mm.calls != before+1 || mm.posts[len(mm.posts)-1].Message != rejectionText("incompatible_model_profile") {
		t.Fatal("lost model refusal", err)
	}
}
