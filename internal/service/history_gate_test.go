package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

// Exercise the real submission and before_run with two disjoint workspaces.
// Every refusal must retain the new input and prevent the old download.
type historyGateCase struct {
	name, kind                               string
	legacy, predecessor, move, shrink, stale bool
	absent, noPlan, invalidPlan, refuse      bool
	late, swap, lateMove, wrongAuthor        bool
	drop, expired, changedFile, allow        bool
}

func TestHistoryFileGate(t *testing.T) {
	cases := []historyGateCase{
		{name: "G-unchanged", kind: "G", allow: true},
		{name: "G-late-reader", kind: "G", late: true},
		{name: "G-swap-late", kind: "G", late: true, swap: true},
		{name: "P-team-change", kind: "P", move: true},
		{name: "P-late-reader", kind: "P", late: true},
		{name: "P-swap-late", kind: "P", late: true, swap: true},
		{name: "P-unchanged", kind: "P", allow: true},
		{name: "P-no-team-evidence", kind: "P", legacy: true},
		{name: "P-legacy-without-recovery", kind: "P", legacy: true, noPlan: true},
		{name: "P-unavailable-session", kind: "P", absent: true, allow: true},
		{name: "P-unavailable-session-late-swap", kind: "P", absent: true, late: true, swap: true},
		{name: "P-signed-without-recovery", kind: "P", allow: true, noPlan: true},
		{name: "P-no-plan-swap", kind: "P", noPlan: true, late: true, swap: true},
		{name: "P-no-plan-team-changed", kind: "P", noPlan: true, lateMove: true},
		{name: "P-no-plan-changed-file", kind: "P", noPlan: true, changedFile: true},
		{name: "P-recovery-denied", kind: "P", refuse: true},
		{name: "P-broken-recovery", kind: "P", invalidPlan: true},
		{name: "P-unchanged-prior", kind: "P", predecessor: true, legacy: true},
		{name: "O-without-recovery", kind: "O", noPlan: true, allow: true},
		{name: "O-recovery-denied", kind: "O", refuse: true},
		{name: "O-no-plan-team-changed", kind: "O", noPlan: true, lateMove: true},
		{name: "O-no-plan-swap", kind: "O", noPlan: true, late: true, swap: true},
		{name: "O-no-plan-shrink", kind: "O", noPlan: true, shrink: true},
		{name: "O-no-plan-author", kind: "O", noPlan: true, wrongAuthor: true},
		{name: "D-gate-missing", kind: "D", drop: true, noPlan: true},
		{name: "D-no-plan-expired", kind: "D", expired: true, noPlan: true},
		{name: "D-no-plan-live", kind: "D", noPlan: true, allow: true},
		{name: "O-stale-roles", kind: "O", stale: true},
	}
	for _, agent := range []string{"mark", "devkord", "counsel", "finance", "cxassist", "new-" + uuid.NewString()} {
		for _, tc := range cases {
			t.Run(agent+"/"+tc.name, func(t *testing.T) { checkHistoryGate(t, agent, tc) })
		}
	}
}

func checkHistoryGate(t *testing.T, agent string, tc historyGateCase) {
	t.Helper()
	e, a, mm, _, key, w := protectedFixture(t)
	corporateDirectory(t)
	const fresh = "gggggggggggggggggggggggggg"
	const oldFile = "ffffffffffffffffffffffffff"
	const newReader = "nnnnnnnnnnnnnnnnnnnnnnnnnn"
	const otherTeam = "vvvvvvvvvvvvvvvvvvvvvvvvvv"
	const team = "tttttttttttttttttttttttttt"
	const clarify = "@orpheus use just the first column"
	mm.channel.Type = tc.kind
	if tc.kind == "P" || tc.kind == "O" {
		mm.channel.TeamID = team
	}
	if tc.shrink || tc.swap {
		previous := strings.Repeat("m", 26)
		w.Access.IdentityProjection.Subjects[previous] = config.SubjectID("78")
		mm.audience = append(mm.audience, previous)
	}
	changeReaders := func(ids []string) []string {
		if tc.swap {
			ids[len(ids)-1] = newReader
			return ids
		}
		return append(ids, newReader)
	}

	mm.posts[0].FileIDs = []string{oldFile}
	author := mm.posts[0].UserID
	appendAccessPost(mm, key, strings.Repeat("u", 26), author, clarify, 1200)
	w.AgentID = agent
	w.Services = []string{"kord"}
	w.GroupMessages = tc.kind == "G"
	w.PrivateChannels, w.DirectMessages, w.PublicTeamAudience = true, true, true
	w.ParticipantRouting, w.RetryThreadAccess = true, true
	w.Access.VerifyAccountCards = true
	w.Access.ScopeContext = map[string]any{"agent_id": agent, "policy_space_id": "participants"}
	w.Access.IdentityProjection.ActorField = "actor_user_id"
	w.Access.IdentityProjection.AudienceField = "reader_user_ids"
	w.HistoryFilePolicy = &config.HistoryFilePolicy{PolicySpace: "prior"}
	w.StartOnMention = new(true)
	w.MessageBatchWindow = config.Duration(time.Second)
	source := &publicAudienceSource{accessSource: mm, team: slices.Clone(mm.audience), revision: "roles-1"}
	e.MM = source

	// Only loopback endpoints in the offline container. The hook must fetch
	// the saved file again (no cache or index copied between workspaces).
	var phase atomic.Int32
	var downloads [2]atomic.Int32
	var rosterReads atomic.Int32
	var history atomic.Value
	submitted := make(chan api.CreateSession, 1)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(out)
		out.Header().Set("Content-Type", "application/json")
		if r.Method == "POST" && r.URL.Path == "/api/v1/sessions" {
			var body api.CreateSession
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				http.Error(out, "bad input", 400)
				return
			}
			submitted <- body
			out.WriteHeader(202)
			_ = enc.Encode(api.Accepted{SessionID: uuid.New(), RunID: uuid.New(), MessageID: uuid.New()})
			return
		}
		if r.Method != "GET" {
			t.Error("unexpected write")
			http.Error(out, "wrong method", http.StatusMethodNotAllowed)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/history") {
			_ = enc.Encode(history.Load())
			return
		}
		i := phase.Load()
		ids := slices.Clone(mm.audience)
		if i == 1 && tc.late {
			ids = changeReaders(ids)
		}
		prefix, field, target := "channels/"+key.Channel, "channel_id", key.Channel
		if tc.kind == "O" {
			prefix, field, target = "teams/"+mm.channel.TeamID, "team_id", mm.channel.TeamID
		}
		path := strings.TrimPrefix(r.URL.Path, "/api/v4/")
		switch path {
		case "users/me":
			_ = enc.Encode(map[string]string{"id": mm.bot})
		case "channels/" + key.Channel:
			ch := mm.channel
			if i == 1 && tc.lateMove {
				ch.TeamID = otherTeam
			}
			_ = enc.Encode(ch)
		case prefix + "/stats":
			_ = enc.Encode(map[string]any{field: target, "member_count": len(ids), "active_member_count": len(ids)})
		case prefix + "/members":
			rosterReads.Add(1)
			var members []map[string]string
			for _, id := range ids {
				members = append(members, map[string]string{field: target, "user_id": id})
			}
			_ = enc.Encode(members)
		case "files/" + fresh:
			_, _ = out.Write([]byte("new"))
		case "files/" + oldFile:
			downloads[i].Add(1)
			_, _ = out.Write([]byte("png"))
		default:
			for _, post := range mm.posts {
				if path == "posts/"+post.ID {
					if i == 1 && tc.refuse && post.ID == strings.Repeat("u", 26) {
						http.Error(out, "denied", http.StatusForbidden)
						return
					}
					if i == 1 && tc.wrongAuthor && post.ID == key.Root {
						post.UserID = newReader
					}
					_ = enc.Encode(post)
					return
				}
				if path == "posts/"+post.ID+"/files/info" {
					infos, _ := mm.fakeSource.Files(r.Context(), post.ID)
					if i == 1 && tc.changedFile && post.ID == key.Root {
						infos[0].Name = "another.png"
					}
					_ = enc.Encode(infos)
					return
				}
			}
			http.NotFound(out, r)
		}
	}))
	defer server.Close()
	w.Mattermost.BaseURL = server.URL
	key.Source = w.Mattermost.Source(e.Bot.ID)
	e.SourceID = key.Source
	cfg := e.Config
	cfg.Orpheus.BaseURL = server.URL
	c, err := orpheus.New(cfg, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	send := func(p pending) api.CreateSession {
		t.Helper()
		if p.Session != "" || p.Run != "" {
			t.Fatal("expected a fresh session")
		}
		if _, err := c.Submit(t.Context(), p.Workflow, p.Envelope, p.Messages, "", "", p.Predecessor); err != nil {
			t.Fatal(err)
		}
		return <-submitted
	}
	prepare := func(body api.CreateSession, dir string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", *body.Configuration.Hooks.BeforeRun)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "ORPHEUS_WORKSPACE_PATH=" + dir, "ORPHEUS_RUN_ID=" + uuid.NewString(), "ORPHEUS_SESSION_ID=" + uuid.NewString(), w.Mattermost.TokenEnv + "=fake"}
		for k, v := range *body.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("before_run: %v %s", err, output)
		}
		raw, err := os.ReadFile(filepath.Join(dir, attachments.Base, "current-run.json"))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	initial := w
	if tc.predecessor {
		// Original workflow fixture fingerprint measured on 09326b8.
		initial.EffectiveRevision = "1:95d81b68bf2e376d9c373c72c6eec622f9cc14d6515281aafe01b60ce9fc554a"
	}
	if err = e.Thread(t.Context(), initial, key, mm.channel, true); err != nil || len(a.attempts) != 1 {
		t.Fatalf("initial admission: %v", err)
	}
	if tc.legacy {
		// Emulate an older receipt: omit the field before signing, not after.
		ac := a.attempts[0].Envelope.AccessContext
		task, err := agentcontract.Decode(*ac.Assignment)
		if err != nil {
			t.Fatal(err)
		}
		task.MattermostTeamID = ""
		if err = task.Seal(os.Getenv("ORPHEUS_AUDIENCE_SECRET")); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(task)
		if err != nil {
			t.Fatal(err)
		}
		ac.Assignment = new(json.RawMessage(raw))
	}
	first := send(a.attempts[0])
	if len(first.Messages) != 2 {
		t.Fatalf("expected task and clarification, got %d", len(first.Messages))
	}
	file := a.attempts[0].Envelope.Request.Files[0]
	oldDir := t.TempDir()
	prepare(first, oldDir)
	saved, err := os.ReadFile(filepath.Join(oldDir, file.Path))
	if err != nil || string(saved) != "png" || downloads[0].Load() != 1 {
		t.Fatalf("initial attachment: %v", err)
	}
	if err = os.RemoveAll(oldDir); err != nil {
		t.Fatal(err)
	} // only this test's temporary workspace
	completeAccessRun(a)
	s := &a.snapshot.Sessions[0]
	s.ExternalKey = key.External()
	s.Services = slices.Clone(a.attempts[0].Workflow.Services)
	// Round-trip the real client payload through a simulated history endpoint.
	// Keep the receiver's exact metadata, do not manufacture a historic team.
	var items []api.MessageItem
	for i, m := range first.Messages {
		items = append(items, api.MessageItem{Type: "message", Message: api.Message{ID: uuid.New(), RunID: uuid.MustParse(s.Runs[0].ID), Role: "user", Text: m.Text, Metadata: m.Metadata, ExternalKey: m.ExternalKey, DeliveryStatus: new(api.MessageDeliveryStatus("delivered")), RegisteredSequence: fmt.Sprint(i + 1), Position: &api.Position{RunNumber: 1, ItemIndex: i}}})
	}
	history.Store(map[string]any{"items": items, "event_cursor": "2"})
	s.Messages, err = c.History(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	env, record, err := initialInput(*s, s.Runs[0])
	if err != nil || record.Delivery != "delivered" || record.ExternalKey != key.MessageKey(key.Root) {
		t.Fatalf("initial record: %v", err)
	}
	prior, err := e.signedThreadInput(initial, key, env)
	if err != nil || prior.Agent != agent || len(prior.Attachments) != 1 || prior.Attachments[0].ID != oldFile || !strings.Contains(prior.Text, clarify) {
		t.Fatalf("signed input: %v", err)
	}
	teamRecorded := bytes.Contains(record.Metadata, []byte(team))
	if teamRecorded != (tc.kind == "O" || tc.kind == "P" && !tc.legacy) || (tc.kind == "O" && (len(prior.Audience.Groups) != 1 || prior.Audience.Groups[0].TeamID != team)) || (tc.kind != "O" && (prior.Audience.Kind != "exact" || len(prior.Audience.Groups) != 0)) {
		t.Fatal("unexpected historic team evidence")
	}
	if tc.kind == "P" && !tc.legacy {
		if prior.MattermostTeamID != team {
			t.Fatal("missing signed team")
		}
		changed := prior
		changed.MattermostTeamID = otherTeam
		if changed.Verify(os.Getenv("ORPHEUS_AUDIENCE_SECRET"), prior.Confirmation.ObservedAt) == nil {
			t.Fatal("receipt did not bind team")
		}
	}
	s.Messages = append(s.Messages, conversation.Message{Role: "assistant", Kind: "answer", RunID: s.Runs[0].ID, Position: 2})
	mm.posts = append(mm.posts, mattermost.Post{ID: strings.Repeat("b", 26), ChannelID: key.Channel, RootID: key.Root, UserID: e.Bot.ID, CreateAt: 2000, Message: "prior answer", Props: map[string]json.RawMessage{}})
	appendAccessPost(mm, key, strings.Repeat("s", 26), author, "@orpheus continue", 4000, fresh)
	run, _ := recordRecoveryAnswer(t, a, mm, key)
	if tc.absent {
		s.SandboxState = "unavailable"
	}
	if !prior.UsesDeliveryJournal() {
		run.Deliveries = nil
	}
	if tc.move {
		mm.channel.TeamID = otherTeam
	}
	if tc.shrink || tc.stale {
		if tc.shrink {
			mm.audience = mm.audience[:len(mm.audience)-1]
		}
		source.team = slices.Clone(mm.audience)
		source.revision = "roles-2"
	}
	phase.Store(1)
	if err = e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(a.attempts) != 2 {
		t.Fatalf("fresh admission: %v count=%d", err, len(a.attempts))
	}
	p := a.attempts[1]
	next := send(p)
	if tc.invalidPlan {
		(*next.Env)["MM_RECOVERY_PLAN"] = "{"
	}
	if tc.refuse && (*next.Env)["MM_RECOVERY_PLAN"] == "" {
		t.Fatal("expected recovery plan")
	}
	if tc.noPlan {
		delete(*next.Env, "MM_RECOVERY_PLAN")
	}
	if tc.drop {
		delete(*next.Env, "MM_HISTORY_FILES")
	}
	if tc.expired {
		var guard map[string]any
		if err := json.Unmarshal([]byte((*next.Env)["MM_HISTORY_FILES"]), &guard); err != nil {
			t.Fatal(err)
		}
		guard["observed"] = 1
		raw, _ := json.Marshal(guard)
		(*next.Env)["MM_HISTORY_FILES"] = string(raw)
	}
	for _, m := range next.Messages {
		if strings.Contains(m.Text, "ORIGINAL_REQUEST_BODY") || strings.Contains(m.Text, clarify) || strings.Contains(m.Text, "prior answer") {
			t.Fatal("old text in active input")
		}
	}
	current, err := e.signedThreadInput(w, key, p.Envelope)
	if err != nil || current.InvocationID == prior.InvocationID || !slices.Equal(p.Envelope.AccessProof.AudienceSubjects, mm.audience) {
		t.Fatalf("current scope mismatch: %v", err)
	}
	if tc.kind == "P" && current.MattermostTeamID != mm.channel.TeamID {
		t.Fatal("current team missing")
	}
	if tc.absent && p.Envelope.RecoveryPlan != "" {
		t.Fatal("unexpected recovery plan")
	}
	if tc.kind == "P" && !tc.legacy && !tc.move && !tc.absent && p.Envelope.RecoveryPlan == "" {
		t.Fatal("missing P plan")
	}
	if (tc.legacy || tc.move) && p.Envelope.RecoveryPlan != "" {
		t.Fatal("unproved P transcript selected")
	}
	dir := t.TempDir()
	raw := prepare(next, dir)
	if tc.kind == "P" || tc.kind == "G" {
		wantText := tc.allow && !tc.noPlan && !tc.absent
		if bytes.Contains(raw, []byte("ORIGINAL_REQUEST_BODY")) != wantText || bytes.Contains(raw, []byte(clarify)) != wantText {
			t.Error("wrong private transcript")
		}
	}
	freshBytes, err := os.ReadFile(filepath.Join(dir, attachments.InputPath(fresh, "image.png")))
	if err != nil || string(freshBytes) != "new" {
		t.Fatalf("fresh input lost: %v", err)
	}
	if len(current.Attachments) == 0 || current.Attachments[0].ID != fresh {
		t.Fatal("fresh input not assigned first")
	}
	data, err := os.ReadFile(filepath.Join(dir, file.Path))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	t.Logf("teamRecorded=%t recovery=%t inputs=%d roster=%d oldDownloads=%d oldBytes=%t freshBytes=true", teamRecorded, (*next.Env)["MM_RECOVERY_PLAN"] != "", len(current.Attachments), rosterReads.Load(), downloads[1].Load(), err == nil)
	if tc.allow {
		if !bytes.Equal(data, saved) || downloads[1].Load() != 1 || rosterReads.Load() == 0 {
			t.Error("verified historical bytes or independent roster check missing")
		}
	} else if err == nil || downloads[1].Load() != 0 || bytes.Contains(raw, []byte(attachments.Hash(saved))) {
		t.Error("unverified old input reached workspace")
	}
	if tc.move || tc.legacy || tc.shrink || tc.stale {
		if len(current.Attachments) != 1 {
			t.Error("unproved old file in assignment")
		}
	} else if len(current.Attachments) != 2 {
		t.Error("expected old candidate at admission")
	}
}
