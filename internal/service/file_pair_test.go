package service

import (
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/sandbox"
	api "github.com/orpheus-agents/orpheus/client"
)

func TestParticipantFileScriptPair(t *testing.T) {
	// Captured from the same unmarked workflow and both embedded hook pairs.
	type release struct{ revision, before, after string }
	indexed := release{"1:264930b6a4d1a05d629b3c80d301fd3abbfcf0111e175976198119c7ac4fdde5",
		"949e1cc6f9f779c6c586407fc94ef91bc68d18a5e0d5ce5932e2c56a0dbb23f8",
		"be540c0a46cd731e97a2339cdf94dabf438cd2c56c55a83431efd1bfe08caf4a"}
	recovery := release{"1:d245908e0ea735072b468eb605f12812668b53964d3594265b86cef70135ab8c",
		"be4b5583c4e533cd9b3ec2388166d5ab2665d4748ca8abc02207c21544e74926",
		"2100a154af93fd01391aceee934d1369b40153c6997424bca56d59c1fb7e80bb"}

	e, core, mm, _, key, _ := protectedFixture(t)
	skillDirectory(t)
	mm.channel.TeamID = strings.Repeat("a", 26)
	w := skillWorkflow(t, "mark", "original", "", "", mm)
	from, to := indexed, recovery
	if w.EffectiveRevision == indexed.revision {
		from, to = to, from
	}
	if w.EffectiveRevision != to.revision ||
		attachments.Hash([]byte(sandbox.BeforeRun())) != to.before ||
		attachments.Hash([]byte(sandbox.AfterRun())) != to.after {
		t.Fatal("workflow or embedded commands differ from the measured pair")
	}
	e.SourceID = w.Mattermost.Source(e.Bot.ID)
	key.Source = e.SourceID
	old := w
	old.EffectiveRevision = from.revision
	if err := e.Thread(t.Context(), old, key, mm.channel, true); err != nil || len(core.submitted) != 1 {
		t.Fatal("initial admission", err)
	}
	s := &core.snapshot.Sessions[0]
	s.ExternalKey, s.SandboxTemplate, s.Services = key.External(), w.SandboxTemplate, core.submitted[0].Workflow.Services
	s.FileScriptRefresh = true
	s.FileScriptAttempts = &[]api.FileScriptAttempt{}
	s.Hooks = conversation.FileHooks{
		Before:          attachments.Hash([]byte("full service command")),
		ConnectorBefore: from.before, After: from.after, TimeoutSeconds: w.HookTimeoutSeconds,
	}

	marked := skillWorkflow(t, "mark", "original", strings.Repeat("b", 64), "prior", mm)
	if canContinue(marked, *s) || marked.RetainsRevision(from.revision) ||
		marked.PreviousFileRevision(from.revision) || marked.RecoveryRevision(from.revision) {
		t.Fatal("unmarked pair granted access to a skill workflow")
	}
	appendAccessPost(mm, key, strings.Repeat("q", 26), mm.audience[1], "@orpheus continue", 4000)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.attempts) != 1 {
		t.Fatal("active run interrupted", err)
	}
	completeAccessRun(core)
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(core.submitted) != 2 {
		t.Fatal("follow-up admission", err)
	}
	next := core.submitted[1]
	pair := next.Envelope.FileScripts
	if next.Session != s.ID || next.Run != "" || pair == nil ||
		pair.ExpectedBeforeRunSha256 != s.Hooks.Before || pair.ExpectedAfterRunSha256 != from.after ||
		pair.BeforeRun != sandbox.BeforeRun() || pair.AfterRun != sandbox.AfterRun() {
		t.Fatalf("expected the exact file script change in the original session (same session=%t, update=%t)",
			next.Session == s.ID, pair != nil)
	}
}
