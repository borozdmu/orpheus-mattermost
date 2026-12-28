package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/sandbox"
	"github.com/orpheus-agents/orpheus-mattermost/internal/testutil"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	agentcontract "github.com/orpheus-agents/orpheus/agentcontract"
)

func TestHistoryFilePolicy(t *testing.T) {
	for _, tc := range []string{"same", "bound hash", "current workflow", "previous files", "previous files new recipient", "direct", "group", "changed type", "open", "changed team", "new recipient", "request budget", "manifest budget", "full", "unrelated receipt", "reassigned", "edited", "different root", "different audience", "removed service", "undelivered", "before cutover", "other policy", "deleted", "not verified", "same session", "active run", "other agent", "wrong namespace", "public", "new input first", "retry selected", "retry omitted", "retry file changed", "retry deleted"} {
		t.Run(tc, func(t *testing.T) {
			e, a, mm, _, key, w := protectedFixture(t)
			mm.posts[0].FileIDs = []string{"ffffffffffffffffffffffffff"}
			w.Access.ScopeContext = map[string]any{"agent_id": "finance", "policy_space_id": "prior"}
			delete(w.Access.IdentityProjection.Subjects, "nnnnnnnnnnnnnnnnnnnnnnnnnn")
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
				t.Fatal(err)
			}
			completeAccessRun(a)
			old := &a.snapshot.Sessions[0]
			old.ExternalKey = key.External()
			old.Services = []string{"kord", "google"}
			orig := a.attempts[0]
			if len(orig.Envelope.Request.Files) != 1 {
				t.Fatal("missing test file")
			}
			sum := attachments.Hash([]byte("png"))
			if tc == "same" || strings.HasPrefix(tc, "retry ") {
				hook := &old.Runs[0].Hooks[0]
				hook.Completeness = "complete"
				hook.Output = fmt.Sprintf("Mattermost input hashes %s [%q]\n", attachments.ObjectHash(orig.Envelope.Request), sum)
			}
			oldAccess := *w.Access
			live := *w.Access
			live.ScopeContext = map[string]any{"agent_id": "finance", "policy_space_id": "current"}
			live.VerifyAccountCards = true
			w.Access = &live
			w.HistoryFilePolicy = &config.HistoryFilePolicy{PolicySpace: "prior"}
			w.Services = []string{"kord", "google", "extra"}
			w.AgentID = "finance"
			w.EffectiveRevision = "participants"
			w.ParticipantRouting = true
			w.HistoryNamespaces = []string{w.ID}
			w.Since = time.Now().Add(time.Hour)
			next := pending{Workflow: w, Envelope: conversation.Envelope{Source: key.Source, Workflow: key.Workflow, Channel: key.Channel, Root: key.Root, AccessProof: &conversation.AccessProof{AudienceSubjects: mm.audience, Audience: &agentcontract.Audience{Kind: "exact", Complete: true, ChannelID: key.Channel, ChannelType: "P"}}}}
			next.Envelope.Request = orig.Envelope.Request
			next.Envelope.Request.Files = nil
			next.Envelope.Request.AnchorID = "ssssssssssssssssssssssssss"
			maxBytes := e.Config.MaxRequestBytes
			switch tc {
			case "bound hash":
				// A checksum already present in the accepted descriptor needs no hook output.
				receipt := orig.Envelope
				receipt.Request.Files = []attachments.InputFile{orig.Envelope.Request.Files[0]}
				receipt.Request.Files[0].SHA256 = sum
				old.Messages[0].Metadata = testMetadata(receipt)
			case "current workflow", "previous files", "previous files new recipient", "direct", "group", "changed type", "open", "changed team", "new recipient":
				next.Workflow.HistoryNamespaces = nil
				next.Workflow.EffectiveRevision = orig.Envelope.Revision
				next.Workflow.Since = time.UnixMilli(1)
				next.Workflow.Access = &oldAccess
				next.Workflow.Services = []string{"kord"}
				receipt := orig.Envelope
				if strings.HasPrefix(tc, "previous files") {
					receipt.Revision = "1:95d81b68bf2e376d9c373c72c6eec622f9cc14d6515281aafe01b60ce9fc554a"
					if !next.Workflow.PreviousFileRevision(receipt.Revision) {
						t.Fatal("fixture no longer uses the previous file commands")
					}
					old.Revision, old.LastRunRevision = receipt.Revision, receipt.Revision
				}
				cur := next.Envelope.AccessProof.Audience
				cur.Instance = "https://chat.example.com"
				switch tc {
				case "direct":
					next.Workflow.DirectMessages = true
					cur.ChannelType = "D"
				case "group", "changed type":
					next.Workflow.GroupMessages = true
					cur.ChannelType = "G"
				case "open", "changed team":
					next.Workflow.PublicTeamAudience = true
					cur.ChannelType = "O"
					cur.Kind = "team-current"
					cur.Groups = []agentcontract.AudienceGroup{{Instance: cur.Instance, TeamID: "team", Revision: "new"}}
				}
				source := *cur
				if tc == "changed type" {
					source.ChannelType = "P"
				}
				if cur.ChannelType == "O" {
					source.Groups = []agentcontract.AudienceGroup{{Instance: cur.Instance, TeamID: "team", Revision: "old"}}
					if tc == "changed team" {
						source.Groups[0].TeamID = "other"
					}
				}
				receipt.AccessProof.Audience = &source
				old.Messages[0].Metadata = testMetadata(receipt)
				if tc == "new recipient" || tc == "previous files new recipient" {
					next.Envelope.AccessProof.AudienceSubjects = append(next.Envelope.AccessProof.AudienceSubjects, strings.Repeat("z", 26))
				}
			case "request budget":
				maxBytes = 1
			case "manifest budget":
				next.Envelope.Request.PreviousIndex = ""
				next.Envelope.Request.DeliveredBatches = []string{strings.Repeat("x", 60<<10)}
			case "full":
				for i := range 128 {
					next.Envelope.Request.Files = append(next.Envelope.Request.Files, attachments.InputFile{FileID: fmt.Sprintf("%026d", i)})
				}
			case "unrelated receipt":
				other := old.Messages[0]
				old.Messages[0].Delivery = "pending"
				env := orig.Envelope
				env.Kind = "clarification"
				other.Metadata = testMetadata(env)
				old.Messages = append(old.Messages, other)
			case "edited":
				mm.posts[0].EditAt = 99
			case "deleted":
				mm.posts[0].DeleteAt = 99
			case "different root":
				mm.posts[0].RootID = "another"
			case "different audience":
				next.Envelope.AccessProof.AudienceSubjects = mm.audience[:1]
			case "reassigned":
				live.IdentityProjection.Subjects[mm.posts[0].UserID] = config.SubjectID("43")
			case "removed service":
				next.Workflow.Services = []string{"kord"}
			case "undelivered":
				old.Messages[0].Delivery = "pending"
			case "before cutover":
				next.Workflow.Since = time.UnixMilli(orig.Envelope.WindowEnd)
			case "other policy":
				next.Workflow.HistoryFilePolicy.PolicySpace = "unrelated"
			case "not verified":
				live.VerifyAccountCards = false
			case "same session":
				next.Session = old.ID
			case "active run":
				next.Run = old.Runs[0].ID
			case "other agent":
				next.Workflow.AgentID = "mark"
			case "wrong namespace":
				next.Workflow.HistoryNamespaces = nil
			case "public":
				next.Envelope.AccessProof.Audience.ChannelType = "O"
			case "new input first":
				next.Envelope.Request.Files = orig.Envelope.Request.Files
			}
			var original *attachments.Request
			if strings.HasPrefix(tc, "retry ") {
				first := orig.Envelope.Request
				first.Files = []attachments.InputFile{first.Files[0]}
				first.Files[0].SHA256 = sum
				switch tc {
				case "retry omitted":
					// The first request had no room for this historical file.
					first.Files = nil
				case "retry file changed":
					f := first.Files[0]
					f.Name = "changed"
					first.Files = []attachments.InputFile{f}
				case "retry deleted":
					mm.posts[0].DeleteAt = 99
				}
				original = &first
			}
			for range 2 {
				restoreThreadFiles(&next, live, a.snapshot, mm.posts, maxBytes, original)
			}
			if tc == "same" && len(next.Envelope.Request.Files) == 1 {
				checkRestoredDownload(t, next.Envelope.Request)
			}
			if tc == "current workflow" && len(next.Envelope.Request.Files) == 1 && next.Envelope.Request.Files[0].Status != "unavailable" {
				t.Fatal("historical download allowed without an original digest")
			}
			want := 0
			if tc == "full" {
				want = 128
			}
			if tc == "bound hash" && len(next.Envelope.Request.Files) == 1 {
				if got := next.Envelope.Request.Files[0]; got.Status != "" || got.SHA256 != sum {
					t.Fatal("accepted digest lost")
				}
			}
			if tc == "same" || tc == "bound hash" || tc == "same session" || tc == "current workflow" || tc == "previous files" || tc == "direct" || tc == "group" || tc == "open" || tc == "removed service" || tc == "new input first" || tc == "retry selected" {
				want = 1
			}
			if len(next.Envelope.Request.Files) != want || next.Envelope.Request.PreviousIndex != "" || len(next.Messages) != 0 || live.ScopeContext["policy_space_id"] != "current" {
				t.Fatalf("restored %d, want %d", len(next.Envelope.Request.Files), want)
			}
		})
	}
}

func TestPreparedHashes(t *testing.T) {
	req := attachments.Request{Files: []attachments.InputFile{{FileID: "original"}, {FileID: "failed"}}}
	sum := attachments.Hash([]byte("png"))
	prefix := "Mattermost input hashes " + attachments.ObjectHash(req) + " "
	line := fmt.Sprintf("%s[%q,\"\"]\n", prefix, sum)
	read := func(output, completeness string) []string {
		return preparedHashes(conversation.Run{Hooks: []conversation.Hook{{
			Name: "before_run", Status: "completed", Completeness: completeness, Output: output,
		}}}, req)
	}
	if got := read("diagnostic\n"+line+"installer\n", "complete"); len(got) != 2 || got[0] != sum || got[1] != "" {
		t.Fatal("file association lost")
	}
	for _, invalid := range []string{"", prefix + "[", prefix + "[]", line + line} {
		if read(invalid, "complete") != nil {
			t.Fatal("unusable receipt accepted")
		}
	}
	if read(line, "truncated") != nil {
		t.Fatal("incomplete output accepted")
	}
	req.Files[0].FileID = "different"
	if read(line, "complete") != nil {
		t.Fatal("unrelated receipt accepted")
	}
}

func checkRestoredDownload(t *testing.T, req attachments.Request) {
	t.Helper()
	dir := testutil.HookWorkspace(t)
	file := req.Files[0]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("unexpected request")
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v4/users/me":
			_, _ = fmt.Fprintf(w, `{"id":%q}`, req.BotID)
		case "/api/v4/posts/" + file.PostID:
			_, _ = fmt.Fprintf(w, `{"id":%q,"channel_id":%q,"file_ids":[%q]}`, file.PostID, req.ChannelID, file.FileID)
		case "/api/v4/posts/" + file.PostID + "/files/info":
			_, _ = fmt.Fprintf(w, `[{"id":%q,"post_id":%q,"size":3,"mime_type":"image/png"}]`, file.FileID, file.PostID)
		case "/api/v4/files/" + file.FileID:
			_, _ = w.Write([]byte("png"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"ORPHEUS_WORKSPACE_PATH": dir, "ORPHEUS_RUN_ID": uuid.NewString(), "ORPHEUS_SESSION_ID": uuid.NewString(), "MM_INPUT_MANIFEST": string(raw), "MM_BASE_URL": server.URL, "MM_TOKEN_ENV": "MM_TEST_TOKEN", "MM_TEST_TOKEN": "test", "MM_EXPECTED_BOT_ID": req.BotID, "MM_SOURCE_ID": req.SourceID, "MM_CHANNEL_ID": req.ChannelID} {
		t.Setenv(k, v)
	}
	if out, err := exec.CommandContext(t.Context(), "sh", "-c", sandbox.BeforeRun()).CombinedOutput(); err != nil {
		t.Fatalf("before_run: %v %s", err, out)
	}
	data, err := os.ReadFile(filepath.Join(dir, file.Path))
	if err != nil || string(data) != "png" {
		t.Fatalf("attachment not restored: %v", err)
	}
}
