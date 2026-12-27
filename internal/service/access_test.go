package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/sandbox"
	api "github.com/orpheus-agents/orpheus/client"
)

type accessSource struct {
	*fakeSource
	channel          mattermost.Channel
	audience         []string
	reads, fileReads int
	fail             bool
	users            map[string]mattermost.User
}

func (s *accessSource) Audience(context.Context, string) ([]string, error) {
	s.reads++
	if s.fail {
		return nil, errors.New("audience unavailable")
	}
	return slices.Clone(s.audience), nil
}
func (s *accessSource) Channel(context.Context, string) (mattermost.Channel, error) {
	return s.channel, nil
}
func (s *accessSource) User(ctx context.Context, id string) (mattermost.User, error) {
	if user, ok := s.users[id]; ok {
		return user, nil
	}
	return s.fakeSource.User(ctx, id)
}
func (s *accessSource) Files(ctx context.Context, id string) ([]mattermost.FileInfo, error) {
	s.fileReads++
	return s.fakeSource.Files(ctx, id)
}

type accessAPI struct {
	*fakeAPI
	failure  error
	attempts []pending
}

func (a *accessAPI) Submit(ctx context.Context, w config.Workflow, env conversation.Envelope, messages []conversation.InputMessage, sid, rid, pred string) (conversation.Accepted, error) {
	a.attempts = append(a.attempts, pending{Workflow: w, Envelope: env, Messages: messages, Session: sid, Run: rid, Predecessor: pred})
	if a.failure != nil {
		err := a.failure
		a.failure = nil
		return conversation.Accepted{}, err
	}
	return a.fakeAPI.Submit(ctx, w, env, messages, sid, rid, pred)
}
func protectedFixture(t *testing.T) (*Engine, *accessAPI, *accessSource, *fakeSandbox, conversation.Key, config.Workflow) {
	t.Helper()
	e, a, mm, box, key := fixture(t)
	w := e.Config.Workflows[0]
	w.Access = &config.Access{Namespace: "mattermost:test", BotID: e.Bot.ID,
		ScopeContext: map[string]any{"workspace": "test"},
		IdentityProjection: config.IdentityProjection{ActorField: "requester", AudienceField: "readers", Subjects: map[string]config.SubjectID{
			mm.posts[0].UserID:           config.SubjectID(`42`),
			"nnnnnnnnnnnnnnnnnnnnnnnnnn": config.SubjectID(`77`),
		}},
	}
	w.IncludeIDs = []string{key.Channel}
	w.Links.Enabled = new(false)
	source := &accessSource{fakeSource: mm, channel: mattermost.Channel{ID: key.Channel, Type: "P", Shared: mattermost.LocalChannel}, audience: []string{mm.bot, mm.posts[0].UserID}}
	api := &accessAPI{fakeAPI: a}
	e.MM, e.API = source, api
	return e, api, source, box, key, w
}
func completeAccessRun(a *accessAPI) {
	s := &a.snapshot.Sessions[len(a.snapshot.Sessions)-1]
	s.Runs[len(s.Runs)-1].Status = "completed"
}
func appendAccessPost(s *accessSource, key conversation.Key, id, author, text string, at int64, files ...string) {
	s.posts = append(s.posts, mattermost.Post{ID: id, RootID: key.Root, ChannelID: key.Channel, UserID: author, Message: text, CreateAt: at, FileIDs: files})
}
func TestProtectedAdmissionFrozenAndRecovered(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	a.failure = &orpheus.Error{Status: 429, Code: "capacity_exceeded"}
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil {
		t.Fatal("capacity error lost")
	}
	first := a.attempts[0]
	mm.audience = append(mm.audience, "nnnnnnnnnnnnnnnnnnnnnnnnnn")
	mm.fail = true
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if mm.reads != 1 || !reflect.DeepEqual(first.Envelope, a.attempts[1].Envelope) {
		t.Fatal("retry refreshed snapshot")
	}
	// Restart after acceptance recovers through authoritative history, even if MM
	// membership is unavailable. It must not issue the same invocation again.
	e.pending = nil
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(a.attempts) != 2 || mm.reads != 1 {
		t.Fatal("duplicate accepted run")
	}
}
func TestProtectedAdmissionWaitsForSlot(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	e.Reserve = func(conversation.Key, config.Workflow) bool { return false }
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if mm.reads != 0 || len(a.attempts) != 0 {
		t.Fatal("snapshot taken while waiting")
	}
	e.Reserve = nil
	mm.fail = true
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil || len(a.attempts) != 0 {
		t.Fatal("failed audience admitted")
	}
}
func TestActiveAuthorFilteredBeforeFiles(t *testing.T) {
	e, a, mm, box, key, w := protectedFixture(t)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	outsider := "nnnnnnnnnnnnnnnnnnnnnnnnnn"
	appendAccessPost(mm, key, "ssssssssssssssssssssssssss", outsider, "@orpheus outsider", 4000, "ffffffffffffffffffffffffff")
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(a.attempts) != 1 || box.prepared != 0 || mm.fileReads != 0 {
		t.Fatal("outsider file crossed active boundary")
	}
	appendAccessPost(mm, key, "tttttttttttttttttttttttttt", mm.audience[1], "@orpheus allowed", 5000)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	submitted := a.attempts[len(a.attempts)-1]
	if submitted.Run == "" || len(submitted.Envelope.InputSubjects) != len(submitted.Messages) || strings.Contains(joinedInput(submitted.Messages), "outsider") || mm.reads != 1 {
		t.Fatal("invalid active batch")
	}
	completeAccessRun(a)
	mm.audience = append(mm.audience, outsider)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if a.attempts[len(a.attempts)-1].Envelope.Anchor != "ssssssssssssssssssssssssss" || mm.reads != 3 {
		t.Fatal("excluded trigger did not remain pending")
	}
}
func participantFollowUp(t *testing.T, update bool) (*Engine, *accessAPI, *accessSource, conversation.Key, config.Workflow) {
	t.Helper()
	return participantFollowUpFor(t, update, "finance")
}

func participantFollowUpFor(t *testing.T, update bool, agent string) (*Engine, *accessAPI, *accessSource, conversation.Key, config.Workflow) {
	t.Helper()
	return participantFollowUpAt(t, update, agent, "https://synthetic.invalid", false)
}

func participantFollowUpAt(t *testing.T, update bool, agent, endpoint string, clarify bool) (*Engine, *accessAPI, *accessSource, conversation.Key, config.Workflow) {
	t.Helper()
	e, a, mm, _, key, w := protectedFixture(t)
	corporateDirectory(t)
	w.Services = []string{"kord"}
	w.HistoryFilePolicy = &config.HistoryFilePolicy{PolicySpace: "prior"}
	mm.channel.TeamID = strings.Repeat("a", 26)
	const priorFile = "ffffffffffffffffffffffffff"
	const currentFile = "gggggggggggggggggggggggggg"
	mm.posts[0].FileIDs = []string{priorFile}
	w.AgentID = agent
	w.PrivateChannels = true
	w.ParticipantRouting = true
	w.RetryThreadAccess = true
	w.Mattermost.BaseURL = endpoint
	if clarify {
		w.MessageBatchWindow = config.Duration(time.Second)
		appendAccessPost(mm, key, strings.Repeat("u", 26), mm.audience[1], "@orpheus clarify: budget only", 1200)
	}
	e.SourceID = w.Mattermost.Source(e.Bot.ID)
	key.Source = e.SourceID
	w.Access.VerifyAccountCards = true
	w.Access.ScopeContext = map[string]any{"agent_id": w.AgentID, "policy_space_id": "participants"}
	w.Access.IdentityProjection.ActorField = "actor_user_id"
	w.Access.IdentityProjection.AudienceField = "reader_user_ids"
	delete(w.Access.IdentityProjection.Subjects, "nnnnnnnnnnnnnnnnnnnnnnnnnn")
	w.StartOnMention = new(true)
	w.AutoContinueSingleHumanThreads = new(true)
	e.Config.AutoContinueFrom = time.UnixMilli(1)
	initial := w
	if clarify {
		// Captured from the same workflow fixture on 09326b8.
		initial.EffectiveRevision = "1:95d81b68bf2e376d9c373c72c6eec622f9cc14d6515281aafe01b60ce9fc554a"
	}
	if update {
		initial.EffectiveRevision = "1:9c96d108040d6bbad9e06ed69f350cc3c3fce0730c649260852ab302d399747c"
	}
	if err := e.Thread(t.Context(), initial, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	completeAccessRun(a)
	s := &a.snapshot.Sessions[0]
	s.ExternalKey = key.External()
	if update {
		s.FileScriptRefresh = true
		s.FileScriptAttempts = &[]api.FileScriptAttempt{}
		s.Hooks = conversation.FileHooks{Before: sandbox.PreviousBeforeRunSHA256, ConnectorBefore: sandbox.PreviousBeforeRunSHA256, After: sandbox.PreviousAfterRunSHA256, TimeoutSeconds: w.HookTimeoutSeconds}
	}
	s.Services = slices.Clone(a.attempts[0].Workflow.Services)
	r := &s.Runs[0]
	r.FinalMessageID = "answer"
	s.Messages = append(s.Messages, conversation.Message{ID: r.FinalMessageID, Role: "assistant", Kind: "answer", RunID: r.ID, Position: len(s.Messages)})
	raw, err := json.Marshal(delivery.Receipt{Schema: 1, Source: key.Source, Workflow: key.Workflow, SessionID: s.ID, RunID: r.ID, MessageID: r.FinalMessageID})
	if err != nil {
		t.Fatal(err)
	}
	appendAccessPost(mm, key, strings.Repeat("x", 26), mm.audience[1], "side comment", 1500, strings.Repeat("y", 26))
	mm.posts = append(mm.posts, mattermost.Post{ID: "bbbbbbbbbbbbbbbbbbbbbbbbbb", UserID: e.Bot.ID, ChannelID: key.Channel, RootID: key.Root, Message: "Private prior answer", CreateAt: 2000, Props: map[string]json.RawMessage{delivery.Property: raw}})
	const followUp = "ssssssssssssssssssssssssss"
	appendAccessPost(mm, key, followUp, mm.audience[1], "add the formulas", 4000, currentFile)
	return e, a, mm, key, w
}

func TestScriptScopeChangeRequiresCoreReceipt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clean bool
	}{
		{"same process", true}, {"restart", true}, {"lost reply with receipt", true},
		{"memory only", false}, {"old failed", false}, {"lost reply", false}, {"unknown reason", false},
		{"pending", false}, {"sending", false}, {"confirmed", false}, {"foreign session", false},
		{"foreign thread", false}, {"stale predecessor", false}, {"another anchor", false},
		{"accepted post", false}, {"anchor missing from batch", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, a, mm, key, w := participantFollowUp(t, true)
			s := &a.snapshot.Sessions[0]
			prev := s.Latest().ID
			a.failure = &orpheus.Error{Status: 409, Code: "service_scope_changed"}
			if strings.HasPrefix(tc.name, "lost reply") {
				a.failure = errors.New("response lost")
			}
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil || len(a.attempts) != 2 || len(a.submitted) != 1 {
				t.Fatal("script update retried or accepted", err)
			}
			failed := a.attempts[1]
			if failed.Session != s.ID || failed.Envelope.FileScripts == nil || len(failed.Envelope.Request.Files) != 2 || failed.Predecessor != prev {
				t.Fatal("expected a file script change on the original session")
			}
			anchor := failed.Envelope.Anchor
			claim := api.FileScriptAttempt{
				RequestKey: uuid.MustParse(key.Operation(anchor, "run", s.ID, prev)),
				Anchor:     anchor, TriggerPostIds: slices.Clone(failed.Envelope.TriggerIDs),
				Status: api.FileScriptAttemptStatusFailed, Reason: new(api.FileScriptAttemptReasonServiceScopeChanged),
			}
			switch tc.name {
			case "memory only", "old failed", "lost reply":
				claim.Reason = nil
			case "unknown reason":
				claim.Reason = new(api.FileScriptAttemptReason("other"))
			case "pending", "sending", "confirmed":
				claim.Status = api.FileScriptAttemptStatus(tc.name)
			case "foreign session":
				claim.RequestKey = uuid.MustParse(key.Operation(anchor, "run", uuid.NewString(), prev))
			case "foreign thread":
				other := key
				other.Root = strings.Repeat("z", 26)
				claim.RequestKey = uuid.MustParse(other.Operation(anchor, "run", s.ID, prev))
			case "stale predecessor":
				claim.RequestKey = uuid.MustParse(key.Operation(anchor, "run", s.ID, uuid.NewString()))
			case "another anchor":
				claim.Anchor = strings.Repeat("j", 26)
				claim.TriggerPostIds = append(claim.TriggerPostIds, claim.Anchor)
			case "accepted post":
				claim.TriggerPostIds = append(claim.TriggerPostIds, mm.posts[0].ID)
			case "anchor missing from batch":
				claim.TriggerPostIds = []string{strings.Repeat("j", 26)}
			}
			*s.FileScriptAttempts = []api.FileScriptAttempt{claim}
			originalHistory := slices.Clone(s.Messages)
			if tc.name != "same process" && tc.name != "memory only" {
				e = &Engine{Config: e.Config, MM: e.MM, API: a, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID}
			}
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(a.attempts) != 2 || len(a.submitted) != 1 {
				t.Fatal("reserved input was replayed", err)
			}
			before := mm.reads
			id, file := strings.Repeat("u", 26), strings.Repeat("n", 26)
			appendAccessPost(mm, key, id, mm.audience[1], "independent follow-up", 8500, file)
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(a.attempts) != 3 || len(a.submitted) != 2 {
				t.Fatal("independent input not submitted exactly once", err)
			}
			p := a.attempts[2]
			env := p.Envelope
			if mm.reads <= before || !slices.Equal(env.TriggerIDs, []string{id}) || env.Anchor != id ||
				env.AccessContext.InvocationID != key.Invocation(id) || env.AccessContext.Assignment == nil || p.Predecessor != prev ||
				!reflect.DeepEqual(env.AccessProof, failed.Envelope.AccessProof) || !reflect.DeepEqual(env.AccessContext.ScopeContext, failed.Envelope.AccessContext.ScopeContext) ||
				!slices.Equal(p.Workflow.Services, failed.Workflow.Services) || len(p.Messages) != 1 ||
				!strings.Contains(joinedInput(p.Messages), "independent follow-up") || strings.Contains(joinedInput(p.Messages), "add the formulas") {
				t.Fatal("lost authority or mixed inputs")
			}
			if files := env.Request.Files; len(files) != 2 || files[0].FileID != file || files[1].FileID != mm.posts[0].FileIDs[0] {
				t.Fatal("expected fresh and delivered files only")
			}
			if !tc.clean {
				if p.Session != s.ID || env.FileScripts == nil {
					t.Fatal("unconfirmed scope change moved a request")
				}
				return
			}
			if p.Session != "" || p.Run != "" || env.FileScripts != nil || env.Request.PreviousIndex != "" || env.Request.PreviousBatch != "" ||
				len(env.Request.DeliveredBatches) != 0 || env.ContextStart == nil || env.ContextStart.PostID != id || len(a.snapshot.Sessions) != 2 {
				t.Fatal("independent input reused the incompatible session")
			}
			if old := a.snapshot.Sessions[0]; len(old.Runs) != 1 || old.Latest().ID != prev ||
				!reflect.DeepEqual(old.Messages, originalHistory) || !reflect.DeepEqual(*old.FileScriptAttempts, []api.FileScriptAttempt{claim}) {
				t.Fatal("old history, run or claim changed")
			}
		})
	}
}

func TestScopeChangeKeepsAdmittedSingleHumanFollowUp(t *testing.T) {
	e, a, mm, key, w := participantFollowUp(t, false)
	r := a.snapshot.Sessions[0].Latest()
	last := mm.posts[len(mm.posts)-1]
	priorFile, currentFile, followUp := mm.posts[0].FileIDs[0], last.FileIDs[0], last.ID
	a.failure = &orpheus.Error{Status: 409, Code: "service_scope_changed"}
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(a.attempts) != 3 || len(a.submitted) != 2 {
		t.Fatal("expected one refused continuation and one clean acceptance", len(a.attempts), len(a.submitted))
	}
	old, next := a.attempts[1], a.attempts[2]
	for _, step := range []pending{old, next} {
		files := step.Envelope.Request.Files
		if len(files) != 2 || files[0].FileID != currentFile || files[1].FileID != priorFile || strings.Contains(joinedInput(step.Messages), "side comment") {
			t.Fatal("expected current and verified historical attachments without unrelated input")
		}
	}
	if old.Envelope.ContextStart == nil || old.Envelope.ContextStart.PostID != key.Root || old.Envelope.Request.PreviousIndex == "" {
		t.Fatal("existing history boundary or index changed before reset")
	}
	if old.Envelope.AccessContext.Assignment == nil || !reflect.DeepEqual(old.Envelope.AccessContext, next.Envelope.AccessContext) {
		t.Fatal("same request changed its signed assignment")
	}
	for _, field := range []string{"observation only", "team", "text", "attachment", "readers", "tools"} {
		t.Run(field, func(t *testing.T) {
			changed := next
			changed.Channel = mm.channel // The test API keeps the wire envelope only.
			if field == "team" {
				changed.Channel.TeamID = strings.Repeat("b", 26)
			}
			access, proof := *next.Envelope.AccessContext, *next.Envelope.AccessProof
			changed.Envelope.AccessContext, changed.Envelope.AccessProof = &access, &proof
			access.ContextObservedAt = access.ContextObservedAt.Add(time.Millisecond)
			switch field {
			case "text":
				changed.Messages = slices.Clone(next.Messages)
				changed.Messages[0].Text += " amended"
			case "attachment":
				changed.Envelope.Request.Files = nil
			case "readers":
				proof.AudienceSubjects = proof.AudienceSubjects[:1]
			case "tools":
				proof.ParticipantTools = []string{"another-service"}
			}
			if field != "readers" {
				if err := corporateAssignment(&changed); err != nil {
					t.Fatal(err)
				}
			}
			if sameSubmission(old, changed) != (field == "observation only") {
				t.Fatal("wrong assignment comparison")
			}
		})
	}
	if old.Session == "" || next.Session != "" || next.Run != "" || next.Predecessor != r.ID ||
		next.Envelope.AccessContext.InvocationID != old.Envelope.AccessContext.InvocationID ||
		!slices.Equal(next.Envelope.TriggerIDs, []string{followUp}) || next.Envelope.ContextStart == nil || next.Envelope.ContextStart.PostID != followUp {
		t.Fatal("follow-up identity or clean boundary changed")
	}
	body := joinedInput(next.Messages)
	if !strings.Contains(body, "add the formulas") || strings.Contains(body, "ORIGINAL_REQUEST_BODY") || strings.Contains(body, "Private prior answer") ||
		next.Envelope.Request.PreviousIndex != "" || len(next.Envelope.Request.DeliveredBatches) != 0 {
		t.Fatal("wrong context or files after scope change")
	}
}

func TestScopeChangedCreatesCleanSessionWithSameInvocation(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	completeAccessRun(a)
	appendAccessPost(mm, key, "pppppppppppppppppppppppppp", mm.audience[1], "OLD_PRIVATE_CONTEXT", 2000, "ffffffffffffffffffffffffff")
	appendAccessPost(mm, key, "ssssssssssssssssssssssssss", mm.audience[1], "@orpheus current", 4000, "gggggggggggggggggggggggggg")
	a.failure = &orpheus.Error{Status: 409, Code: "service_scope_changed"}
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	before, after := a.attempts[1], a.attempts[2]
	if before.Session == "" || after.Session != "" || !reflect.DeepEqual(before.Envelope.AccessContext, after.Envelope.AccessContext) || !reflect.DeepEqual(before.Envelope.AccessProof, after.Envelope.AccessProof) || mm.reads != 3 {
		t.Fatal("scope reset reissued identity")
	}
	if after.Envelope.Request.PreviousIndex != "" || len(after.Envelope.Request.DeliveredBatches) != 0 || strings.Contains(joinedInput(after.Messages), "OLD_PRIVATE_CONTEXT") || len(after.Envelope.Request.Files) != 1 || after.Envelope.ContextStart.PostID != after.Envelope.Anchor {
		t.Fatal("old context crossed reset", after.Envelope)
	}
	// A subsequent process inherits the new history boundary, even after deletion
	// of the boundary post; only the new session remains reusable.
	completeAccessRun(a)
	e.pending = nil
	mm.posts = slices.DeleteFunc(mm.posts, func(p mattermost.Post) bool { return p.ID == after.Envelope.Anchor })
	appendAccessPost(mm, key, "tttttttttttttttttttttttttt", mm.audience[1], "@orpheus later", 6000)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	last := a.attempts[len(a.attempts)-1]
	if strings.Contains(joinedInput(last.Messages), "OLD_PRIVATE_CONTEXT") || last.Envelope.ContextStart.PostID != after.Envelope.Anchor {
		t.Fatal("boundary lost on restart")
	}
}
func TestScopeResetKeepsAnUnmentionedFollowUp(t *testing.T) {
	e, _, mm, _, key, w := protectedFixture(t)
	w.AutoContinueSingleHumanThreads = new(true)
	e.Config.AutoContinueFrom = time.UnixMilli(1)
	follow := mattermost.Post{ID: "ssssssssssssssssssssssssss", RootID: key.Root, ChannelID: key.Channel, UserID: mm.posts[0].UserID, Message: "Запиши", CreateAt: 4000}
	mm.posts = append(mm.posts, follow)
	p := pending{Workflow: w, Channel: mm.channel, Session: "old", TriggerPosts: []mattermost.Post{follow},
		Envelope: conversation.Envelope{Source: key.Source, Workflow: key.Workflow, Channel: key.Channel, Root: key.Root, Anchor: follow.ID, TriggerIDs: []string{follow.ID}}}
	clean, err := e.cleanPending(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	if clean.Session != "" || clean.Envelope.Anchor != follow.ID || !slices.Equal(clean.Envelope.TriggerIDs, []string{follow.ID}) || !strings.Contains(joinedInput(clean.Messages), "Запиши") {
		t.Fatal("unmentioned follow-up was dropped from the clean session", clean.Envelope, clean.Messages)
	}
}
func TestScopeChangedStartsCleanSessionForUnmentionedFollowUp(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	enabled := true
	w.AutoContinueSingleHumanThreads = &enabled
	e.Config.AutoContinueFrom = time.UnixMilli(0).UTC()
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	s := &a.snapshot.Sessions[0]
	r := &s.Runs[0]
	r.Status, r.FinalMessageID = "completed", "answer"
	s.Messages = append(s.Messages, conversation.Message{ID: "answer", RunID: r.ID, Role: "assistant", Kind: "answer", Position: 1, Text: "first answer"})
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	appendAccessPost(mm, key, "ssssssssssssssssssssssssss", mm.audience[1], "Запиши", time.Now().Add(time.Minute).UnixMilli())
	a.failure = &orpheus.Error{Status: 409, Code: "service_scope_changed"}
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(a.attempts) != 3 {
		t.Fatal("scope change did not retry the unmentioned follow-up", len(a.attempts))
	}
	before, after := a.attempts[1], a.attempts[2]
	if before.Session == "" || after.Session != "" || !strings.Contains(joinedInput(after.Messages), "Запиши") || strings.Contains(joinedInput(after.Messages), "ORIGINAL_REQUEST_BODY") {
		t.Fatal("unmentioned follow-up did not start a clean session", after.Session, after.Messages)
	}
}
func TestOnlyScopeConflictResets(t *testing.T) {
	for _, failure := range []*orpheus.Error{{Status: 503, Code: "service_scope_changed"}, {Status: 409, Code: "session_busy"}} {
		t.Run(failure.Code+string(rune(failure.Status)), func(t *testing.T) {
			e, a, mm, _, key, w := protectedFixture(t)
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
				t.Fatal(err)
			}
			completeAccessRun(a)
			appendAccessPost(mm, key, "ssssssssssssssssssssssssss", mm.audience[1], "@orpheus next", 4000)
			a.failure = failure
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil {
				t.Fatal("failure swallowed")
			}
			if len(a.attempts) != 2 || len(a.snapshot.Sessions) != 1 {
				t.Fatal("unexpected new session")
			}
		})
	}
}
func TestLostProtectedAdmissionDoesNotReset(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	a.lost = true
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil {
		t.Fatal("lost response not simulated")
	}
	e.pending = nil
	mm.fail = true
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(a.attempts) != 1 || len(a.snapshot.Sessions) != 1 {
		t.Fatal("duplicate invocation")
	}
}
func TestUnknownProvenanceStartsClean(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	unprotected := w
	unprotected.Access = nil
	if err := e.Thread(t.Context(), unprotected, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	completeAccessRun(a)
	appendAccessPost(mm, key, "ssssssssssssssssssssssssss", mm.audience[1], "@orpheus next", 4000)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	last := a.attempts[1]
	if last.Session != "" || len(last.Messages) != 1 || last.Envelope.Request.PreviousIndex != "" {
		t.Fatal("unknown memory resumed")
	}
}

func TestAnotherAuthorKeepsCompatibleSession(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	other := "nnnnnnnnnnnnnnnnnnnnnnnnnn"
	mm.audience = append(mm.audience, other)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	completeAccessRun(a)
	appendAccessPost(mm, key, "ssssssssssssssssssssssssss", other, "@orpheus continue", 4000)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(a.snapshot.Sessions) != 1 || a.attempts[1].Session != a.snapshot.Sessions[0].ID || a.attempts[1].Envelope.AccessContext.Subject.ID != other || a.attempts[1].Envelope.AccessContext.InvocationID == a.attempts[0].Envelope.AccessContext.InvocationID {
		t.Fatal("author change lost compatible session")
	}
}

func TestNoMentionDoesNotStartProtectedRun(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	mm.posts[0].Message = "passive context"
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(a.attempts) != 0 || mm.reads != 0 {
		t.Fatal("passive post started run")
	}
}

func TestProtectedActiveFileKeepsOriginalSnapshot(t *testing.T) {
	e, a, mm, box, key, w := protectedFixture(t)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	mm.fail = true
	appendAccessPost(mm, key, "ssssssssssssssssssssssssss", mm.audience[1], "@orpheus file", 4000, "ffffffffffffffffffffffffff")
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if box.prepared != 1 || mm.reads != 1 || !reflect.DeepEqual(a.attempts[0].Envelope.AccessContext, a.attempts[1].Envelope.AccessContext) || len(a.attempts[1].Envelope.InputSubjects) != 1 {
		t.Fatal("active input changed its run snapshot")
	}
}

func TestAdmissionKeepsProviderScopeAndInputAuthoritySeparate(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	env := a.attempts[0].Envelope
	access := env.AccessContext
	raw, err := json.Marshal(access.ScopeContext)
	if err != nil || string(raw) != `{"readers":[42],"requester":42,"workspace":"test"}` {
		t.Fatalf("unexpected provider projection: %s, %v", raw, err)
	}
	if access.AllowedInputSubjects == nil || len(*access.AllowedInputSubjects) != len(mm.audience) || !slices.Equal(env.AccessProof.AudienceSubjects, mm.audience) {
		t.Fatal("missing explicit input authority or transport proof")
	}
	for _, id := range mm.audience {
		if !slices.Contains(*access.AllowedInputSubjects, api.AccessSubject{Namespace: w.Access.Namespace, ID: id}) {
			t.Fatal("incomplete input authority")
		}
	}
	mapped := w.Access.IdentityProjection.Subjects[mm.audience[1]]
	mapped[0] = '5'
	if string(access.ScopeContext["requester"]) != "42" {
		t.Fatal("frozen scope shares identity mapping storage")
	}
	mapped[0] = '4'
	mm.audience[0] = "nnnnnnnnnnnnnnnnnnnnnnnnnn"
	if err := validateProtectedContext(env, w); err != nil {
		t.Fatal("snapshot retained mutable source data", err)
	}
}

func TestInvalidRestoredAuthorityBlocksFilesAndStartsNextRunClean(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*conversation.Envelope)
	}{
		{"legacy missing input authority", func(e *conversation.Envelope) { e.AccessContext.AllowedInputSubjects = nil }},
		{"legacy missing transport proof", func(e *conversation.Envelope) { e.AccessProof = nil }},
		{"empty input authority", func(e *conversation.Envelope) { e.AccessContext.AllowedInputSubjects = new([]api.AccessSubject{}) }},
		{"incomplete input authority", func(e *conversation.Envelope) {
			e.AccessContext.AllowedInputSubjects = new((*e.AccessContext.AllowedInputSubjects)[:1])
		}},
		{"duplicate input authority", func(e *conversation.Envelope) {
			(*e.AccessContext.AllowedInputSubjects)[0] = (*e.AccessContext.AllowedInputSubjects)[1]
		}},
		{"input namespace mismatch", func(e *conversation.Envelope) { (*e.AccessContext.AllowedInputSubjects)[1].Namespace = "telegram:test" }},
		{"input author outside audience", func(e *conversation.Envelope) {
			(*e.AccessContext.AllowedInputSubjects)[1].ID = "nnnnnnnnnnnnnnnnnnnnnnnnnn"
		}},
		{"subject namespace mismatch", func(e *conversation.Envelope) { e.AccessContext.Subject.Namespace = "mattermost:other" }},
		{"subject outside audience", func(e *conversation.Envelope) { e.AccessContext.Subject.ID = "nnnnnnnnnnnnnnnnnnnnnnnnnn" }},
		{"missing observation", func(e *conversation.Envelope) { e.AccessContext.ContextObservedAt = time.Time{} }},
		{"missing scope", func(e *conversation.Envelope) { e.AccessContext.ScopeContext = nil }},
		{"unconfigured scope field", func(e *conversation.Envelope) { e.AccessContext.ScopeContext["unconfigured"] = json.RawMessage(`[]`) }},
		{"missing actor", func(e *conversation.Envelope) { delete(e.AccessContext.ScopeContext, "requester") }},
		{"wrong actor type", func(e *conversation.Envelope) { e.AccessContext.ScopeContext["requester"] = json.RawMessage(`"42"`) }},
		{"wrong actor", func(e *conversation.Envelope) { e.AccessContext.ScopeContext["requester"] = json.RawMessage(`77`) }},
		{"wrong static context", func(e *conversation.Envelope) {
			e.AccessContext.ScopeContext["workspace"] = json.RawMessage(`"another"`)
		}},
		{"malformed service audience", func(e *conversation.Envelope) { e.AccessContext.ScopeContext["readers"] = json.RawMessage(`{}`) }},
		{"null service audience", func(e *conversation.Envelope) { e.AccessContext.ScopeContext["readers"] = json.RawMessage(`null`) }},
		{"duplicate service readers", func(e *conversation.Envelope) { e.AccessContext.ScopeContext["readers"] = json.RawMessage(`[42,42]`) }},
		{"expanded service readers", func(e *conversation.Envelope) { e.AccessContext.ScopeContext["readers"] = json.RawMessage(`[42,77]`) }},
		{"missing projection digest", func(e *conversation.Envelope) { e.AccessProof.ProjectionDigest = "" }},
		{"changed projection digest", func(e *conversation.Envelope) { e.AccessProof.ProjectionDigest = strings.Repeat("0", 64) }},
		{"empty transport audience", func(e *conversation.Envelope) { e.AccessProof.AudienceSubjects = nil }},
		{"invalid transport audience", func(e *conversation.Envelope) { e.AccessProof.AudienceSubjects[0] = "bad" }},
		{"duplicate transport audience", func(e *conversation.Envelope) { e.AccessProof.AudienceSubjects[0] = e.AccessProof.AudienceSubjects[1] }},
		{"missing own bot", func(e *conversation.Envelope) { e.AccessProof.AudienceSubjects = e.AccessProof.AudienceSubjects[1:] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, a, mm, box, key, w := protectedFixture(t)
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
				t.Fatal(err)
			}
			session := &a.snapshot.Sessions[0]
			initial := &session.Messages[len(session.Messages)-1]
			env, err := conversation.Decode(initial.Metadata)
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(&env)
			initial.Metadata = testMetadata(env)
			appendAccessPost(mm, key, "pppppppppppppppppppppppppp", mm.audience[1], "OLD_PRIVATE_CONTEXT", 2000, "ffffffffffffffffffffffffff")
			appendAccessPost(mm, key, "ssssssssssssssssssssssssss", mm.audience[1], "@orpheus next", 4000, "gggggggggggggggggggggggggg")
			e.pending = nil
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil {
				t.Fatal("invalid recovered authority admitted")
			}
			if len(a.attempts) != 1 || box.prepared != 0 || mm.fileReads != 0 || mm.reads != 1 {
				t.Fatal("invalid authority reached context, files or new admission")
			}
			completeAccessRun(a)
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
				t.Fatal(err)
			}
			next := a.attempts[len(a.attempts)-1]
			if len(a.snapshot.Sessions) != 2 || next.Session != "" || next.Envelope.ContextStart.PostID != next.Envelope.Anchor || next.Envelope.Request.PreviousIndex != "" || len(next.Envelope.Request.Files) != 1 || strings.Contains(joinedInput(next.Messages), "OLD_PRIVATE_CONTEXT") || strings.Contains(joinedInput(next.Messages), "ORIGINAL_REQUEST_BODY") {
				t.Fatal("untrusted context crossed clean boundary")
			}
		})
	}
}

func TestReorderedExplicitInputAuthorityPreservesSession(t *testing.T) {
	e, a, mm, box, key, w := protectedFixture(t)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	initial := &a.snapshot.Sessions[0].Messages[0]
	env, err := conversation.Decode(initial.Metadata)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(*env.AccessContext.AllowedInputSubjects)
	initial.Metadata = testMetadata(env)
	appendAccessPost(mm, key, "ssssssssssssssssssssssssss", mm.audience[1], "@orpheus allowed", 4000, "ffffffffffffffffffffffffff")
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(a.snapshot.Sessions) != 1 || len(a.attempts) != 2 || box.prepared != 1 || mm.reads != 1 {
		t.Fatal("input list ordering changed authority")
	}
}

func TestAdmissionRejectsUnmappedOrUnconfirmedReaders(t *testing.T) {
	for name, change := range map[string]func(*accessSource, *config.Access){
		"missing actor mapping":  func(s *accessSource, a *config.Access) { delete(a.IdentityProjection.Subjects, s.posts[0].UserID) },
		"unmapped silent reader": func(s *accessSource, a *config.Access) { s.audience = append(s.audience, "zzzzzzzzzzzzzzzzzzzzzzzzzz") },
		"duplicate audience":     func(s *accessSource, a *config.Access) { s.audience = append(s.audience, s.audience[1]) },
		"missing own bot":        func(s *accessSource, a *config.Access) { s.audience = s.audience[1:] },
		"actor outside audience": func(s *accessSource, a *config.Access) { s.audience[1] = "nnnnnnnnnnnnnnnnnnnnnnnnnn" },
		"mapped other bot": func(s *accessSource, a *config.Access) {
			id := "nnnnnnnnnnnnnnnnnnnnnnnnnn"
			s.audience = append(s.audience, id)
			s.users = map[string]mattermost.User{id: {ID: id, IsBot: true}}
		},
		"deleted reader": func(s *accessSource, a *config.Access) {
			id := "nnnnnnnnnnnnnnnnnnnnnnnnnn"
			s.audience = append(s.audience, id)
			s.users = map[string]mattermost.User{id: {ID: id, DeleteAt: 1}}
		},
		"unconfirmed reader": func(s *accessSource, a *config.Access) {
			id := "nnnnnnnnnnnnnnnnnnnnnnnnnn"
			s.audience = append(s.audience, id)
			s.users = map[string]mattermost.User{id: {ID: s.audience[1]}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, a, mm, box, key, w := protectedFixture(t)
			change(mm, w.Access)
			err := e.Thread(t.Context(), w, key, mm.channel, true)
			printable := name == "missing actor mapping" || name == "unmapped silent reader"
			if (err == nil) != printable || (mm.calls == 1) != printable {
				t.Fatal("unexpected admission notice", err)
			}
			if len(a.attempts) != 0 || box.prepared != 0 {
				t.Fatal("invalid audience reached execution")
			}
		})
	}
}

func TestProjectionSupportsServiceStringsAndLargeIntegers(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	other := "nnnnnnnnnnnnnnnnnnnnnnnnnn"
	mm.audience = append(mm.audience, other)
	w.Access.IdentityProjection.ActorField = "requester_id"
	w.Access.IdentityProjection.AudienceField = "visible_to"
	w.Access.IdentityProjection.Subjects[mm.audience[1]] = config.SubjectID(`9007199254740993`)
	w.Access.IdentityProjection.Subjects[other] = config.SubjectID(`"person-77"`)
	w.Access.ScopeContext = map[string]any{"project": map[string]any{"id": 123, "rules": []string{"read"}}}
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(a.attempts[0].Envelope.AccessContext.ScopeContext)
	if err != nil || string(raw) != `{"project":{"id":123,"rules":["read"]},"requester_id":9007199254740993,"visible_to":[9007199254740993,"person-77"]}` {
		t.Fatalf("service projection changed identity: %s, %v", raw, err)
	}
}

func TestRetiredProjectionWithholdsMissingPostWithoutBlockingReplay(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	completeAccessRun(a)
	session := a.snapshot.Sessions[0]
	run := session.Runs[0]
	w.Access.Peer = &config.PeerRecipient{ID: "pppppppppppppppppppppppppp", Field: "peer_id"}
	p := &delivery.Publisher{MM: mm, Key: key, BotID: e.Bot.ID, Posts: mm.posts}
	before := mm.calls
	if err := e.publish(t.Context(), p, session, run, w); !errors.Is(err, errProjectionChanged) {
		t.Fatalf("same revision with inconsistent authority: %v", err)
	}
	w.EffectiveRevision += ":new-projection"
	if err := e.publish(t.Context(), p, session, run, w); err != nil {
		t.Fatal(err)
	}
	if mm.calls != before || e.outputQueue[run.ID] {
		t.Fatal("obsolete output was published or left queued")
	}
}

func TestMappingChangeDoesNotReinterpretActiveSnapshot(t *testing.T) {
	e, a, mm, box, key, w := protectedFixture(t)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	changed := w
	changed.Access = new(*w.Access)
	changed.Access.IdentityProjection.Subjects = maps.Clone(w.Access.IdentityProjection.Subjects)
	changed.Access.IdentityProjection.Subjects[mm.audience[1]] = config.SubjectID(`43`)
	changed.EffectiveRevision += ":new-projection"
	appendAccessPost(mm, key, "ssssssssssssssssssssssssss", mm.audience[1], "@orpheus new projection", 4000, "ffffffffffffffffffffffffff")
	if err := e.Thread(t.Context(), changed, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(a.attempts) != 1 || box.prepared != 0 || mm.fileReads != 0 || mm.reads != 1 {
		t.Fatal("changed mapping altered active run")
	}
	completeAccessRun(a)
	if err := e.Thread(t.Context(), changed, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	next := a.attempts[len(a.attempts)-1]
	if len(a.snapshot.Sessions) != 2 || next.Session != "" || next.Envelope.ContextStart.PostID != next.Envelope.Anchor || next.Envelope.Request.PreviousIndex != "" || strings.Contains(joinedInput(next.Messages), "ORIGINAL_REQUEST_BODY") {
		t.Fatal("changed mapping resumed previous memory")
	}
	if string(next.Envelope.AccessContext.ScopeContext["requester"]) != "43" || string(a.attempts[0].Envelope.AccessContext.ScopeContext["requester"]) != "42" || next.Envelope.AccessProof.ProjectionDigest == a.attempts[0].Envelope.AccessProof.ProjectionDigest {
		t.Fatal("mapping snapshot was not frozen")
	}
}

func TestFixedPeerRecipient(t *testing.T) {
	const peer = "pppppppppppppppppppppppppp"
	const other = "nnnnnnnnnnnnnnnnnnnnnnnnnn"
	for _, scenario := range []string{"valid", "missing peer", "missing human", "human instead of peer", "deleted peer", "unknown recipient", "peer trigger"} {
		t.Run(scenario, func(t *testing.T) {
			e, a, mm, _, key, w := protectedFixture(t)
			w.Access.Peer = &config.PeerRecipient{ID: peer, Field: "peer_id"}
			mm.audience = append(mm.audience, other, peer)
			mm.users = map[string]mattermost.User{peer: {ID: peer, IsBot: true}}
			switch scenario {
			case "missing peer":
				mm.audience = slices.Delete(mm.audience, 3, 4)
			case "missing human":
				mm.audience = slices.Delete(mm.audience, 2, 3)
			case "human instead of peer":
				mm.users[peer] = mattermost.User{ID: peer}
			case "deleted peer":
				mm.users[peer] = mattermost.User{ID: peer, IsBot: true, DeleteAt: 1}
			case "unknown recipient":
				mm.audience[2] = "zzzzzzzzzzzzzzzzzzzzzzzzzz"
			case "peer trigger":
				if _, _, err := projectAccess(*w.Access, mm.audience, peer); err == nil {
					t.Fatal("peer can be an actor")
				}
				return
			}
			err := e.Thread(t.Context(), w, key, mm.channel, true)
			if scenario != "valid" {
				if (err == nil) != (scenario == "unknown recipient") || len(a.attempts) != 0 || (mm.calls == 1) != (scenario == "unknown recipient") {
					t.Fatal("invalid recipient set reached execution or unexpected notice")
				}
				return
			}
			if err != nil || len(a.attempts) != 1 {
				t.Fatalf("expected admission: %v", err)
			}
			env := a.attempts[0].Envelope
			if string(env.AccessContext.ScopeContext["peer_id"]) != `"`+peer+`"` || validateProtectedContext(env, w) != nil {
				t.Fatal("peer absent from authenticated service context")
			}
			for _, source := range *env.AccessContext.AllowedInputSubjects {
				if source.ID == peer {
					t.Fatal("peer can supply inputs")
				}
			}
		})
	}
}

func TestFixedPeerDeliveryRechecksAudience(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	const peer = "pppppppppppppppppppppppppp"
	delete(w.Access.IdentityProjection.Subjects, "nnnnnnnnnnnnnnnnnnnnnnnnnn")
	w.Access.Peer = &config.PeerRecipient{ID: peer, Field: "peer_id"}
	mm.audience = append(mm.audience, peer)
	mm.users = map[string]mattermost.User{peer: {ID: peer, IsBot: true}}
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	s := &a.snapshot.Sessions[0]
	r := &s.Runs[0]
	r.Status, r.FinalMessageID = "completed", "final"
	s.Messages = append(s.Messages, conversation.Message{ID: "final", RunID: r.ID, Role: "assistant", Kind: "answer", Position: 1, Text: "private answer"})
	mm.audience = append(mm.audience, "zzzzzzzzzzzzzzzzzzzzzzzzzz")
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || mm.calls != 1 || strings.Contains(mm.posts[len(mm.posts)-1].Message, "private answer") {
		t.Fatal("private result not withheld", err)
	}
	mm.audience = mm.audience[:len(mm.audience)-1]
	for range 2 {
		if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
			t.Fatal(err)
		}
	}
	if mm.calls != 2 || !strings.Contains(mm.posts[len(mm.posts)-1].Message, "private answer") {
		t.Fatal("failed to deliver once to restored audience")
	}
}

func TestLocalServicesRejectsBeforeDispatchWhenPolicyUnavailable(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	const peer = "pppppppppppppppppppppppppp"
	w.Access.LocalServices = true
	w.Access.Peer = &config.PeerRecipient{ID: peer, Field: "peer_id"}
	w.Services = []string{"kord-google"}
	mm.audience = append(mm.audience, "nnnnnnnnnnnnnnnnnnnnnnnnnn", peer)
	mm.users = map[string]mattermost.User{peer: {ID: peer, IsBot: true}}
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || mm.calls != 1 || !strings.Contains(mm.posts[len(mm.posts)-1].Message, "проверить права") {
		t.Fatalf("policy failure must block: %v", err)
	}
	if len(a.attempts) != 0 {
		t.Fatal("dispatched with unavailable local policy")
	}
}

func TestLocalProviderProjectionPinsPeerWithoutProviderField(t *testing.T) {
	const peer = "pppppppppppppppppppppppppp"
	for _, scenario := range []string{"valid", "missing peer", "peer author", "unmapped human"} {
		t.Run(scenario, func(t *testing.T) {
			_, _, mm, _, _, w := protectedFixture(t)
			w.Access.Peer = &config.PeerRecipient{ID: peer, Field: "peer_id"}
			w.Access.LocalServices, w.Access.LocalProviderContext = true, true
			w.Access.ScopeContext["policy_space_id"] = "test." + peer
			audience := append(slices.Clone(mm.audience), "nnnnnnnnnnnnnnnnnnnnnnnnnn", peer)
			actor := mm.posts[0].UserID
			switch scenario {
			case "missing peer":
				audience = audience[:len(audience)-1]
			case "peer author":
				actor = peer
			case "unmapped human":
				audience[2] = "zzzzzzzzzzzzzzzzzzzzzzzzzz"
			}
			scope, allowed, err := projectAccess(*w.Access, audience, actor)
			if scenario != "valid" {
				if err == nil {
					t.Fatal("unverified projection admitted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, exists := scope["peer_id"]; exists {
				t.Fatal("non-provider field included")
			}
			if string(scope["policy_space_id"]) != `"test.`+peer+`"` || string(scope["requester"]) != "42" {
				t.Fatal("observed scope changed")
			}
			var readers []int
			if json.Unmarshal(scope["readers"], &readers) != nil || !slices.Equal(readers, []int{42, 77}) {
				t.Fatal("reader projection changed", readers)
			}
			for _, subject := range allowed {
				if subject.ID == peer {
					t.Fatal("peer became allowed author")
				}
			}
		})
	}
}

func TestParticipantMigrationDoesNotRepublishRetiredOutput(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	completeAccessRun(a)
	s := a.snapshot.Sessions[0]
	run := s.Runs[0]
	run.FinalMessageID = "answer"
	s.Messages = append(s.Messages, conversation.Message{ID: "answer", RunID: run.ID, Role: "assistant", Kind: "answer", Position: 1, Text: "retired answer"})
	env, err := contract(s, run)
	if err != nil {
		t.Fatal(err)
	}
	w.EffectiveRevision += ":new"
	w.ParticipantRouting = true
	w.HistoryNamespaces = []string{w.ID}
	w.Since = time.UnixMilli(env.WindowEnd + 1)
	p := &delivery.Publisher{MM: mm, Key: key, BotID: e.Bot.ID, Posts: mm.posts}
	if err = e.publish(t.Context(), p, s, run, w); err != nil {
		t.Fatal(err)
	}
	if mm.calls != 0 || e.outputQueue[run.ID] {
		t.Fatal("old answer posted without a receipt")
	}
}

func TestParticipantRejectionSurvivesFileUpgrade(t *testing.T) {
	testParticipantRejectionSurvivesFileUpgrade(t, "finance", &orpheus.Error{Status: 409, Code: "service_credentials_conflict"})
}

func TestIncompatibleModelSurvivesFileUpgrade(t *testing.T) {
	for _, agent := range []string{"devkord", "mark", "counsel", "finance", "cxassist"} {
		t.Run(agent, func(t *testing.T) {
			testParticipantRejectionSurvivesFileUpgrade(t, agent, &orpheus.Error{Status: 422, Code: "incompatible_model_profile"})
		})
	}
}

func testParticipantRejectionSurvivesFileUpgrade(t *testing.T, agent string, refusalErr *orpheus.Error) {
	t.Helper()
	e, a, mm, key, w := participantFollowUpFor(t, true, agent)
	if refusalErr.Code == "incompatible_model_profile" {
		w.ParticipantModels = true
		e.MM = withSelectedModel(mm, w.Profile)
	} else {
		a.snapshot.Sessions[0].SandboxState = "deleted"
	}
	mm.posts[len(mm.posts)-1].Message = "@orpheus add the formulas"
	previous := w
	previous.EffectiveRevision = "1:9c96d108040d6bbad9e06ed69f350cc3c3fce0730c649260852ab302d399747c"
	if !w.PreviousFileRevision(previous.EffectiveRevision) {
		t.Fatal("fixture no longer represents the prior file release")
	}
	a.failure = refusalErr
	if err := e.Thread(t.Context(), previous, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(a.attempts) != 2 || mm.calls == 0 {
		t.Fatalf("expected one terminal refusal, got %d attempts and %d posts", len(a.attempts), mm.calls)
	}
	posts := mm.calls
	old := a.attempts[1].Envelope
	if w.ParticipantModels && (a.attempts[1].Session != a.snapshot.Sessions[0].ID || old.ModelProfile == nil || *old.ModelProfile != w.Profile+"--new") {
		t.Fatal("expected to change the model on the existing session")
	}
	var refusal delivery.Receipt
	if err := json.Unmarshal(mm.posts[len(mm.posts)-1].Props[delivery.Property], &refusal); err != nil || refusal.MessageID != "input_rejected" || refusal.Revision != previous.EffectiveRevision {
		t.Fatal("no confirmed rejection for the previous release", err)
	}
	e = &Engine{Config: e.Config, MM: e.MM, API: a, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID}
	for range 2 {
		if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
			t.Fatal(err)
		}
		if len(a.attempts) != 2 || mm.calls != posts {
			t.Fatalf("after upgrade: attempts after initial run=%d, extra notices=%d", len(a.attempts)-1, mm.calls-posts)
		}
	}
	const next = "uuuuuuuuuuuuuuuuuuuuuuuuuu"
	const file = "vvvvvvvvvvvvvvvvvvvvvvvvvv"
	appendAccessPost(mm, key, next, mm.audience[1], "@orpheus next question", 6000, file)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if len(a.attempts) != 3 || mm.calls != posts {
		t.Fatal("new independent question lost or repeated")
	}
	got := a.attempts[2].Envelope
	if !slices.Equal(got.TriggerIDs, []string{next}) || got.AccessContext == nil || got.AccessContext.Assignment == nil ||
		got.AccessContext.InvocationID == old.AccessContext.InvocationID || len(got.Request.Files) != 2 ||
		got.Request.Files[0].FileID != file || got.Request.Files[1].FileID != strings.Repeat("f", 26) {
		t.Fatal("expected fresh admission with the new file and the previously accepted file")
	}
}
