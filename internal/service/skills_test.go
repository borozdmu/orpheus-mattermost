package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/sandbox"
	api "github.com/orpheus-agents/orpheus/client"
)

// Keep all skill admission checks in memory, including the directory response.
func skillDirectory(t *testing.T) {
	t.Helper()
	original := accountDirectoryHTTP
	t.Cleanup(func() { accountDirectoryHTTP = original })
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", "https://directory.invalid")
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_TOKEN", strings.Repeat("d", 32))
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("a", 32))
	accountDirectoryHTTP = &http.Client{Transport: localRoundTrip(func(r *http.Request) (*http.Response, error) {
		defer func() { _ = r.Body.Close() }()
		var in struct {
			ID     string         `json:"request_id"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			return nil, err
		}
		result := "true"
		if in.Params["tool_recipients"] != nil {
			result = `{"services":[]}`
		}
		body := fmt.Sprintf(`{"request_id":%q,"ok":true,"result":%s}`, in.ID, result)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

func skillWorkflow(t *testing.T, agent, template, digest, prior string, mm *accessSource) config.Workflow {
	t.Helper()
	dir := t.TempDir()
	var bundle string
	if digest != "" {
		bundle = fmt.Sprintf("skill_bundle_sha256: %q\ncompatible_sandbox_templates: [%q]\n", digest, prior)
	}
	body := fmt.Sprintf(`---
id: assistant
revision: "1"
reconcile_from: "1970-01-01T00:00:00Z"
profile: default
sandbox_template: %s
%sagent_id: %s
participant_routing: true
private_channels: true
services: [kord]
history_namespaces: [retired]
history_file_policy: {policy_space_id: prior}
link_expansion: {enabled: false}
mattermost: {base_url: "https://synthetic.invalid", token_env: TEST_BOT_TOKEN}
access_context:
  namespace: mattermost:test
  bot_id: %s
  verify_account_cards: true
  scope_context: {agent_id: %s, policy_space_id: members}
  identity_projection: {actor_field: actor_user_id, audience_field: reader_user_ids}
---
Continue the draft.
`, template, bundle, agent, mm.bot, agent)
	if err := os.WriteFile(filepath.Join(dir, "assistant.md"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKFLOWS_DIR", dir)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	w, err := cfg.Workflows[0].ForChat(mm.channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Synthetic directory bindings for both the original and new reader.
	w.Access.IdentityProjection.Subjects = map[string]config.SubjectID{mm.posts[0].UserID: config.SubjectID("42"), strings.Repeat("n", 26): config.SubjectID("77")}
	return w
}

func TestSkillBundleParticipantThread(t *testing.T) {
	for _, agent := range []string{"devkord", "mark", "counsel", "finance", "cxassist"} {
		t.Run(agent, func(t *testing.T) {
			e, core, mm, _, key, _ := protectedFixture(t)
			skillDirectory(t)
			old := skillWorkflow(t, agent, "original", "", "", mm)
			next := skillWorkflow(t, agent, "updated", strings.Repeat("b", 64), "original", mm)
			back := skillWorkflow(t, agent, "original", strings.Repeat("c", 64), "updated", mm)
			e.SourceID = old.Mattermost.Source(e.Bot.ID)
			key.Source = e.SourceID
			mm.posts[0].FileIDs = []string{strings.Repeat("f", 26)}
			poll := func(w config.Workflow, count int) {
				t.Helper()
				if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.attempts) != count {
					t.Fatalf("want %d attempts, got %d: %v", count, len(core.attempts), err)
				}
			}
			e.Config.Workflows[0] = old
			poll(old, 1)
			s := &core.snapshot.Sessions[0]
			// Finish delivery before switching the active route or changing readers.
			finishBefore := func(next config.Workflow) {
				t.Helper()
				completeAccessRun(core)
				p := &delivery.Publisher{MM: mm, Key: key, BotID: mm.bot, Posts: mm.posts}
				before := mm.calls
				if err := e.publish(t.Context(), p, *s, *s.Latest(), e.Config.Workflows[0]); err != nil || mm.calls != before+1 {
					t.Fatalf("expected one completion notice, got %d: %v", mm.calls-before, err)
				}
				e.Config.Workflows[0] = next
			}
			s.SandboxTemplate = old.SandboxTemplate
			s.ExternalKey = key.External()
			unlisted := skillWorkflow(t, agent, "updated", strings.Repeat("b", 64), "unrelated", mm)
			if canContinue(unlisted, *s) {
				t.Fatal("undeclared template transition")
			}
			s.Services = slices.Clone(core.submitted[0].Workflow.Services)
			s.FileScriptRefresh = true
			s.FileScriptAttempts = &[]api.FileScriptAttempt{}
			setHooks := func(before, after string) {
				s.Hooks = conversation.FileHooks{Before: attachments.Hash([]byte(before + "service installer")), ConnectorBefore: attachments.Hash([]byte(before)), After: attachments.Hash([]byte(after)), TimeoutSeconds: old.HookTimeoutSeconds}
			}
			setHooks(sandbox.BeforeRun(), sandbox.AfterRun())
			original := core.submitted[0].Envelope
			for i, w := range []config.Workflow{next, next, back, back} {
				file := fmt.Sprintf("%026d", 100+i)
				appendAccessPost(mm, key, fmt.Sprintf("%026d", i+1), mm.audience[1], "@orpheus continue", int64(4000+3000*i), file)
				poll(w, i+1) // Never refresh during a run.
				finishBefore(w)
				previous := s.Latest().ID
				poll(w, i+2)
				got := core.submitted[i+1]
				env := got.Envelope
				if got.Session != s.ID || got.Run != "" || len(core.snapshot.Sessions) != 1 || env.Revision != w.EffectiveRevision ||
					env.Request.PreviousIndex != attachments.IndexPath(previous) || env.Request.PreviousBatch != core.submitted[i].Envelope.Request.BatchRef() ||
					env.ContextStart == nil || *env.ContextStart != *original.ContextStart || env.AccessContext.Assignment == nil ||
					env.AccessContext.InvocationID == original.AccessContext.InvocationID || !slices.Equal(got.Workflow.Services, s.Services) ||
					len(env.Request.Files) < 2 || env.Request.Files[0].FileID != file || env.Request.Files[len(env.Request.Files)-1].FileID != mm.posts[0].FileIDs[0] {
					t.Fatalf("step %d lost session, input history, files or assignment", i)
				}
				if i%2 == 0 {
					pair := env.FileScripts
					prefix := "#!/bin/sh\n# orpheus-skills-sha256=" + w.SkillBundleSHA256 + "\n"
					if pair == nil || pair.ExpectedBeforeRunSha256 != s.Hooks.Before || pair.ExpectedAfterRunSha256 != s.Hooks.After ||
						pair.BeforeRun != prefix+strings.TrimPrefix(sandbox.BeforeRun(), "#!/bin/sh\n") || pair.AfterRun != prefix+strings.TrimPrefix(sandbox.AfterRun(), "#!/bin/sh\n") {
						t.Fatal("incorrect transition or installer digest")
					}
					setHooks(pair.BeforeRun, pair.AfterRun)
					if canContinue(old, *s) {
						t.Fatal("unmarked release silently retained changed programs")
					}
					e = &Engine{Config: e.Config, MM: mm, API: core, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID}
				} else if env.FileScripts != nil {
					t.Fatal("repeated transition")
				}
			}
			finishBefore(next)
			mm.audience = append(mm.audience, strings.Repeat("n", 26))
			appendAccessPost(mm, key, strings.Repeat("z", 26), mm.audience[1], "@orpheus new audience", 20000)
			poll(next, 6)
			last := core.submitted[5]
			if last.Session != "" || last.Envelope.FileScripts != nil || last.Envelope.Request.PreviousIndex != "" || len(last.Envelope.Request.Files) != 0 || last.Envelope.ContextStart.PostID != last.Envelope.Anchor {
				t.Fatal("new audience inherited previous workspace, history or files")
			}
		})
	}
}

func (a *accessAPI) Sessions(_ context.Context, _, _ string) ([]conversation.Session, error) {
	return a.snapshot.Sessions, nil
}

func skillFollowUp(t *testing.T, agent string) (*Engine, *accessAPI, *accessSource, conversation.Key, config.Workflow) {
	t.Helper()
	e, core, mm, _, key, _ := protectedFixture(t)
	skillDirectory(t)
	old := skillWorkflow(t, agent, "original", "", "", mm)
	next := skillWorkflow(t, agent, "updated", strings.Repeat("b", 64), "original", mm)
	e.SourceID = old.Mattermost.Source(e.Bot.ID)
	key.Source = e.SourceID
	e.Config.Workflows[0] = old
	if err := e.Thread(t.Context(), old, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	completeAccessRun(core)
	s := &core.snapshot.Sessions[0]
	s.SandboxTemplate, s.ExternalKey = old.SandboxTemplate, key.External()
	s.Services = slices.Clone(core.submitted[0].Workflow.Services)
	s.FileScriptRefresh = true
	s.FileScriptAttempts = &[]api.FileScriptAttempt{}
	s.Hooks = conversation.FileHooks{Before: attachments.Hash([]byte(sandbox.BeforeRun())), After: attachments.Hash([]byte(sandbox.AfterRun())), TimeoutSeconds: old.HookTimeoutSeconds}
	// Settle the completed run's empty-result notice before the next question.
	if err := e.Thread(t.Context(), old, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	e.Config.Workflows[0] = next
	id := strings.Repeat("q", 26)
	appendAccessPost(mm, key, id, mm.audience[1], "@orpheus continue", 4000, strings.Repeat("f", 26))
	return e, core, mm, key, next
}

func TestSkillBundleLateDeletion(t *testing.T) {
	for _, agent := range []string{"devkord", "mark", "counsel", "finance", "cxassist"} {
		for _, state := range []string{"deleting", "deleted", "unavailable"} {
			t.Run(agent+"/"+state, func(t *testing.T) {
				e, core, mm, key, next := skillFollowUp(t, agent)
				calls, post := mm.calls, mm.posts[len(mm.posts)-1]
				// Preparation sees the old, reusable session. Core has since removed it.
				stale := conversation.Snapshot{Sessions: slices.Clone(core.snapshot.Sessions)}
				core.snapshot.Sessions[0].SandboxState = state
				if err := e.reconcile(t.Context(), next, key, mm.channel, true, stale); err != nil {
					t.Fatal(err)
				}
				if queued, _, _ := e.queues(); len(core.attempts) != 1 || mm.calls != calls || queued != 1 {
					t.Fatal("sent to a removed workspace or consumed an unattempted question")
				}
				reads := mm.reads
				for range 2 {
					if err := e.Thread(t.Context(), next, key, mm.channel, true); err != nil {
						t.Fatal(err)
					}
				}
				if len(core.attempts) != 2 || len(core.snapshot.Sessions) != 2 || mm.calls != calls || mm.reads <= reads {
					t.Fatal("expected one fresh admission with current access")
				}
				got := core.attempts[1]
				env := got.Envelope
				if got.Session != "" || got.Run != "" || env.FileScripts != nil || env.Request.PreviousIndex != "" ||
					env.Request.PreviousBatch != "" || len(env.Request.DeliveredBatches) != 0 ||
					env.Anchor != post.ID || !strings.Contains(joinedInput(got.Messages), "continue") ||
					len(env.Request.Files) != 1 || env.Request.Files[0].FileID != post.FileIDs[0] ||
					env.ContextStart == nil || env.ContextStart.PostID != env.Anchor || env.AccessContext == nil || env.AccessContext.Assignment == nil {
					t.Fatal("recovered input lost its question, attachment or authority, or reused the old index")
				}
			})
		}
		for _, code := range []string{"session_unavailable", "file_script_attempt_conflict", "unknown"} {
			t.Run(agent+"/"+code, func(t *testing.T) {
				e, core, mm, key, next := skillFollowUp(t, agent)
				calls, id := mm.calls, mm.posts[len(mm.posts)-1].ID
				poll := func() error { return e.Thread(t.Context(), next, key, mm.channel, true) }
				if code == "unknown" {
					core.failure = errors.New("lost response")
				} else {
					core.failure = &orpheus.Error{Status: 409, Code: code}
				}
				err := poll()
				if len(core.attempts) != 2 || core.attempts[1].Envelope.FileScripts == nil {
					t.Fatal("expected one update attempt")
				}
				s := &core.snapshot.Sessions[0]
				s.SandboxState = "deleted"
				if code == "unknown" {
					if err == nil || poll() == nil || len(core.attempts) != 2 || mm.calls != calls {
						t.Fatal("unknown submission was retried or reported as rejected")
					}
					return
				}
				if err != nil || mm.calls != calls+1 || mm.posts[len(mm.posts)-1].Message != rejectionText(code) {
					t.Fatal("missing final refusal", err)
				}
				if code == "session_unavailable" {
					*s.FileScriptAttempts = []api.FileScriptAttempt{{Anchor: id, TriggerPostIds: []string{id}, Status: api.FileScriptAttemptStatusFailed}}
				}
				e = &Engine{Config: e.Config, MM: mm, API: core, Bot: e.Bot, SourceID: e.SourceID}
				if err := poll(); err != nil || len(core.attempts) != 2 || mm.calls != calls+1 {
					t.Fatal("repeated rejected submission or notice after restart", err)
				}
				next = skillWorkflow(t, agent, "original", strings.Repeat("c", 64), "updated", mm)
				if err := poll(); err != nil || len(core.attempts) != 2 || mm.calls != calls+1 {
					t.Fatal("return replayed a rejected question", err)
				}
				appendAccessPost(mm, key, strings.Repeat("y", 26), mm.audience[1], "@orpheus independent", 7000)
				if err := poll(); err != nil || len(core.attempts) != 3 || core.attempts[2].Session != "" || len(core.attempts[2].Envelope.Request.Files) != 0 {
					t.Fatal("refusal blocked or contaminated independent input", err)
				}
			})
		}
	}
}

func TestSkillBundleMissingConfirmation(t *testing.T) {
	e, core, mm, key, next := skillFollowUp(t, "finance")
	stale := conversation.Snapshot{Sessions: slices.Clone(core.snapshot.Sessions)}
	s := &core.snapshot.Sessions[0]
	// A different thread's deletion is not proof about this session.
	s.ExternalKey, s.SandboxState = "other", "deleted"
	calls := mm.calls
	if err := e.reconcile(t.Context(), next, key, mm.channel, true, stale); err == nil || len(core.attempts) != 1 || mm.calls != calls {
		t.Fatal("unconfirmed session admitted or treated as a final refusal")
	}
	s.ExternalKey = key.External()
	if err := e.Thread(t.Context(), next, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	if queued, _, _ := e.queues(); queued != 1 || mm.calls != calls || len(core.attempts) != 1 {
		t.Fatal("lost unattempted input while waiting for confirmation")
	}
	if err := e.Thread(t.Context(), next, key, mm.channel, true); err != nil || len(core.attempts) != 2 || core.attempts[1].Session != "" {
		t.Fatal("failed to prepare a fresh session", err)
	}
}

func TestSkillBundleLostReply(t *testing.T) {
	e, core, mm, key, next := skillFollowUp(t, "finance")
	s := &core.snapshot.Sessions[0]
	id := mm.posts[len(mm.posts)-1].ID
	core.failure = errors.New("unconfirmed response")
	poll := func() error { return e.Thread(t.Context(), next, key, mm.channel, true) }
	if err := poll(); err == nil || len(core.attempts) != 2 || core.attempts[1].Envelope.FileScripts == nil {
		t.Fatal("missing attempt", err)
	}
	if err := poll(); err == nil || len(core.attempts) != 2 {
		t.Fatal("repeated uncertain submission", err)
	}
	*s.FileScriptAttempts = []api.FileScriptAttempt{{Anchor: id, TriggerPostIds: []string{id}, Status: api.FileScriptAttemptStatusSending}}
	e = &Engine{Config: e.Config, MM: mm, API: core, Sandbox: e.Sandbox, Bot: e.Bot, SourceID: e.SourceID}
	if err := poll(); err != nil || len(core.attempts) != 2 {
		t.Fatal("replayed reserved input", err)
	}
	other := strings.Repeat("y", 26)
	appendAccessPost(mm, key, other, mm.audience[1], "@orpheus independent", 7000)
	if err := poll(); err != nil || len(core.attempts) != 3 {
		t.Fatal("lost new input", err)
	}
	last := core.attempts[2]
	if last.Session != s.ID || !slices.Equal(last.Envelope.TriggerIDs, []string{other}) || len(last.Envelope.Request.Files) != 0 || last.Envelope.FileScripts == nil {
		t.Fatal("reserved file or question leaked into a different request")
	}
}

type skillNoticeFault struct {
	*accessSource
	core  *accessAPI
	fault string
}

func (m *skillNoticeFault) Thread(ctx context.Context, id string) ([]mattermost.Post, error) {
	if m.fault == "read" && len(m.core.attempts) > 1 {
		m.fault = ""
		return nil, errors.New("temporary thread read failure")
	}
	return m.accessSource.Thread(ctx, id)
}
func (m *skillNoticeFault) Create(ctx context.Context, post mattermost.CreatePost) (mattermost.Post, error) {
	if m.fault == "send" && len(m.core.attempts) > 1 {
		m.fault = ""
		return mattermost.Post{}, errors.New("temporary rejection notice failure")
	}
	return m.accessSource.Create(ctx, post)
}

func TestSkillNoticeRetry(t *testing.T) {
	for _, agent := range []string{"devkord", "mark", "counsel", "finance", "cxassist"} {
		for _, code := range []string{"session_unavailable", "file_script_attempt_conflict"} {
			for _, failure := range []string{"read", "send"} {
				t.Run(agent+"/"+code+"/"+failure, func(t *testing.T) {
					e, core, mm, key, next := skillFollowUp(t, agent)
					fault := &skillNoticeFault{mm, core, failure}
					e.MM = fault
					poll := func() error { return e.Thread(t.Context(), next, key, mm.channel, true) }
					calls, id := mm.calls, mm.posts[len(mm.posts)-1].ID
					core.failure = &orpheus.Error{Status: 409, Code: code}
					if err := poll(); err == nil || fault.fault != "" || len(core.attempts) != 2 {
						t.Fatal("notice failure not observed", err)
					}
					s := &core.snapshot.Sessions[0]
					s.SandboxState = "deleted"
					if code == "session_unavailable" {
						*s.FileScriptAttempts = []api.FileScriptAttempt{{Anchor: id, TriggerPostIds: []string{id}, Status: api.FileScriptAttemptStatusFailed}}
					}
					if err := poll(); err != nil || mm.calls != calls+1 || len(core.attempts) != 2 || mm.posts[len(mm.posts)-1].Message != rejectionText(code) {
						t.Fatal("notice lost or input replayed", err)
					}
					appendAccessPost(mm, key, strings.Repeat("x", 26), mm.audience[1], "@orpheus independent", 7000)
					if err := poll(); err != nil || len(core.attempts) != 3 || core.attempts[2].Envelope.Anchor != strings.Repeat("x", 26) {
						t.Fatal("new question blocked", err)
					}
				})
			}
		}
	}
}
