package orpheus

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

func TestSubmitReportMethodChainOverHTTP(t *testing.T) {
	for _, source := range []string{"my", "other"} {
		t.Run(source, func(t *testing.T) { testReportMethodChain(t, source) })
	}
}

func testReportMethodChain(t *testing.T, source string) {
	t.Helper()
	id := func(c string) string { return strings.Repeat(c, 26) }
	hash := func(c string) string { return strings.Repeat(c, 64) }
	const secret = "synthetic-test-receiver-audience-witness"
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", secret)
	card := reportjob.Card{Schema: "orpheus.mattermost.report-card.v1", Job: uuid.NewString(), Workflow: "report", Channel: id("c"), Thread: id("t"), Actor: id("a"), Method: hash("a"), Source: source, Revision: "synthetic", URL: "https://beta-kord.skillum.ai" + reportjob.BasePath}
	first := reportjob.MethodApproval{Schema: "orpheus.mattermost.method-approval.v1", Job: card.Job, Card: card.Digest(), From: card.Method, To: hash("b"), FileName: "first.pyz"}
	second := reportjob.SecondApproval{Schema: "orpheus.mattermost.method-approval.v2", Job: card.Job, Card: card.Digest(), Previous: first.Digest(), From: first.To, To: hash("c"), FileName: "second.pyz", Checkpoint: hash("2"), Position: 24, Stage: 11}
	third := reportjob.ChainedApproval{Schema: "orpheus.mattermost.method-approval.v3", Job: card.Job, Card: card.Digest(), Previous: second.Digest(), From: second.To, To: hash("d"), FileName: "third.pyz", Checkpoint: hash("3"), Position: 34, Stage: 18, StoppedRun: uuid.NewString(), Failure: "marker_size_rejected"}
	r1 := reportjob.MethodRevision{Approval: first.Digest(), Original: card.Thread, OriginalHash: hash("1"), Post: id("1"), PostHash: hash("2"), File: id("6"), From: first.From, To: first.To, First: 9}
	r2 := reportjob.MethodRevision{Approval: second.Digest(), Original: r1.Post, OriginalHash: r1.PostHash, Post: id("2"), PostHash: hash("3"), File: id("7"), From: second.From, To: second.To, First: second.Stage, Previous: &r1}
	r3 := reportjob.MethodRevision{Approval: third.Digest(), Original: r2.Post, OriginalHash: r2.PostHash, Post: id("3"), PostHash: hash("4"), File: id("8"), From: third.From, To: third.To, First: third.Stage, Previous: &r2, StoppedRun: third.StoppedRun}
	approved := reportjob.ChainedApproval{Schema: reportjob.AfterCheckpointSchema, Job: card.Job, Card: card.Digest(), Previous: third.Digest(), From: third.To, To: hash("e"), FileName: "fourth.pyz", Checkpoint: hash("5"), Position: 65, Stage: 31, CheckpointRun: uuid.NewString()}
	r4 := reportjob.MethodRevision{Previous: &r3, Approval: approved.Digest(), Original: r3.Post, OriginalHash: r3.PostHash, Post: id("4"), PostHash: hash("5"), File: id("9"), From: approved.From, To: approved.To, First: 36, CompletedRun: uuid.NewString(), CompletedSHA: hash("6"), CompletedPosition: 76}
	dir := t.TempDir()
	t.Setenv("MM_REPORT_METHOD_APPROVAL_DIR", dir)
	write := func(name, env string, v any) {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if env != "" {
			t.Setenv(env, path)
		}
	}
	write("card.json", "MM_REPORT_JOB_CARD", card)
	write("first.json", "MM_REPORT_METHOD_APPROVAL", first)
	write("second.json", "MM_REPORT_SECOND_METHOD_APPROVAL", second)
	write(second.Digest()+".json", "", third)
	write(third.Digest()+".json", "", approved)
	wf := config.Workflow{ID: card.Workflow, AgentID: "test-agent", Services: []string{"kord", "marketing-google", "other-service"}, EnvFrom: []string{"ORDINARY_SETTING"}, Mattermost: config.Endpoint{TokenEnv: "TEST_MM_TOKEN"}}

	for _, tc := range []struct {
		name                 string
		method               reportjob.MethodRevision
		filename, checkpoint string
		position             int64
		number               int
		change               func(*conversation.Envelope)
	}{
		{"first", r1, first.FileName, hash("1"), 10, r1.First, nil},
		{"second", r2, second.FileName, second.Checkpoint, second.Position, r2.First, nil},
		{"third", r3, third.FileName, third.Checkpoint, third.Position, r3.First, nil},
		{"approved-next-checkpoint", r4, approved.FileName, r4.CompletedSHA, r4.CompletedPosition, r4.First, nil},
		{"checkpoint-first-stage-retry", r4, approved.FileName, r4.CompletedSHA, r4.CompletedPosition, r4.First, nil},
		{"retry-wrong-predecessor", r4, approved.FileName, r4.CompletedSHA, r4.CompletedPosition, r4.First, func(e *conversation.Envelope) { e.Predecessor = e.Report.Prior.Run }},
		{"v3-first-stage-retry", r3, third.FileName, third.Checkpoint, third.Position, r3.First, nil},
		{"changed-confirmed-run", r4, approved.FileName, r4.CompletedSHA, r4.CompletedPosition, r4.First, func(e *conversation.Envelope) { e.Report.Prior.Run = uuid.NewString() }},
		{"continued-after-checkpoint", r4, approved.FileName, hash("7"), 80, r4.First + 1, nil},
		{"registration-unavailable", r3, third.FileName, third.Checkpoint, third.Position, r3.First, nil},
		{"late-source-bootstrap", r4, approved.FileName, hash("7"), 292, r4.First + 1, nil},
		{"late-source-successor", r4, approved.FileName, hash("7"), 292, r4.First + 1, nil},
		{"continued-third", r3, third.FileName, hash("4"), 35, r3.First + 1, nil},
		{"changed-message", r3, third.FileName, third.Checkpoint, third.Position, r3.First, func(e *conversation.Envelope) { e.Versions[0].Hash = hash("f") }},
		{"prior-native-run-changed", r3, third.FileName, third.Checkpoint, third.Position, r3.First, func(e *conversation.Envelope) { e.Predecessor = uuid.NewString() }},
		{"changed-file", r3, third.FileName, third.Checkpoint, third.Position, r3.First, func(e *conversation.Envelope) { e.Request.Files[0].FileID = id("x") }},
		{"changed-filename", r3, third.FileName, third.Checkpoint, third.Position, r3.First, func(e *conversation.Envelope) { e.Request.Files[0].Name = "other.pyz" }},
		{"changed-checkpoint", r3, third.FileName, third.Checkpoint, third.Position, r3.First, func(e *conversation.Envelope) { e.Report.Prior.SHA = hash("f") }},
		{"wrong-position", r3, third.FileName, third.Checkpoint, third.Position, r3.First, func(e *conversation.Envelope) { e.Report.Prior.Position++ }},
		{"changed-approval", r3, third.FileName, third.Checkpoint, third.Position, r3.First, func(e *conversation.Envelope) { e.Report.Method.Approval = hash("f") }},
		{"changed-predecessor", r3, third.FileName, third.Checkpoint, third.Position, r3.First, func(e *conversation.Envelope) {
			p := *e.Report.Method.Previous
			p.Approval = hash("f")
			e.Report.Method.Previous = &p
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			post := tc.method.Post
			s := &reportjob.Stage{Job: card.Job, Card: card.Digest(), Number: tc.number, Method: &tc.method, Storage: hash("7"), Prior: &reportjob.Output{Post: id("p"), File: id("f"), SHA: tc.checkpoint, Position: tc.position, Run: uuid.NewString(), Session: uuid.NewString()}}
			if tc.method.CompletedRun != "" && s.FirstChainedStage() {
				s.Prior.Run = tc.method.CompletedRun
			}
			if tc.name == "checkpoint-first-stage-retry" || tc.name == "retry-wrong-predecessor" || tc.name == "v3-first-stage-retry" {
				s.Attempt, s.RetryRun = 1, uuid.NewString()
			}
			if strings.HasPrefix(tc.name, "late-source-") {
				s.Attempt, s.Diagnostic, s.LateSourceRetry, s.RetryRun = 1, true, true, uuid.NewString()
			}
			e := conversation.Envelope{Schema: 1, Source: "synthetic", Workflow: card.Workflow, Channel: card.Channel, Root: card.Thread, Anchor: post, Versions: []conversation.Version{{ID: post, Hash: tc.method.PostHash}}, Report: s, Request: attachments.Request{Schema: 1, SourceID: "synthetic", ChannelID: card.Channel, RootID: card.Thread, AnchorID: post, Files: []attachments.InputFile{{PostID: post, FileID: tc.method.File, Name: tc.filename, Origin: "thread", Size: 1200, ChannelID: card.Channel}}}}
			predecessor := s.Prior.Run
			if s.MethodSubmitPredecessor() != "" {
				predecessor = s.MethodSubmitPredecessor()
			}
			e.Predecessor = predecessor
			selected := s.Invocation(e.Key().Invocation(post))
			actor := agentcontract.Principal{Namespace: "mattermost:test", ID: card.Actor, PrincipalID: "subject"}
			now := time.Now().UTC()
			task := agentcontract.Assignment{Schema: agentcontract.Version, Agent: wf.AgentID, InvocationID: selected, Author: actor, Readers: []agentcontract.Principal{actor}, Audience: agentcontract.Audience{Kind: "exact", Instance: "test", ChannelID: card.Channel, ChannelType: "P", Complete: true}, Text: "continue report", Attachments: []agentcontract.Attachment{{ID: tc.method.File, Name: tc.filename}}, Delivery: agentcontract.Route{Connector: "mattermost", Source: e.Source, Chat: card.Channel, Thread: card.Thread, Message: post}, Confirmation: agentcontract.Confirmation{Revision: "test", ObservedAt: now}}
			// Exercise the current grant format as well as historical unbound inputs.
			if tc.name == "third" || tc.name == "continued-third" || tc.name == "approved-next-checkpoint" || s.LateSourceRetry {
				binding, err := e.ReportBinding(card)
				if err != nil {
					t.Fatal(err)
				}
				task.ReportJob = &agentcontract.ReportJob{JobID: uuid.MustParse(card.Job), BindingSHA256: binding, InputSHA256: agentcontract.ReportInputSHA256(task.Text), PreviousInvocationID: new(uuid.New())}
			}
			if tc.name == "late-source-bootstrap" {
				task.ReportJob.PreviousInvocationID = nil
			}
			if err := task.Seal(secret); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(task)
			if err != nil {
				t.Fatal(err)
			}
			subject := api.AccessSubject{Namespace: actor.Namespace, ID: actor.ID}
			e.InputSubjects = []api.AccessSubject{subject}
			e.AccessContext = &api.AccessContext{InvocationID: selected, ContextObservedAt: now, Subject: subject, AllowedInputSubjects: new(e.InputSubjects), Assignment: new(json.RawMessage(raw))}
			e.AccessProof = &conversation.AccessProof{Audience: &task.Audience, AudienceSubjects: []string{actor.ID}, ProjectionDigest: hash("1")}
			if tc.change != nil {
				tc.change(&e)
			}
			got := make(chan api.CreateSession, 1)
			registered := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/api/v1/sessions" || r.Header.Get("Idempotency-Key") == "" {
					t.Errorf("unexpected HTTP request %s %s", r.Method, r.URL.Path)
				}
				var b api.CreateSession
				raw, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					t.Error(readErr)
				}
				if task.ReportJob != nil {
					id, err := uuid.Parse(r.Header.Get("Idempotency-Key"))
					if err != nil || !agentcontract.VerifyReportRequest(secret, id, sha256.Sum256(raw), r.Header.Get(agentcontract.ReportRequestHeader)) {
						t.Error("unsigned or modified SDK request")
					}
				} else if r.Header.Get(agentcontract.ReportRequestHeader) != "" {
					t.Error("signed unrelated legacy request")
				}
				if s.MethodSubmitPredecessor() != "" {
					select {
					case recorded := <-registered:
						material, _ := json.Marshal([]string{"orpheus.report-method-submit.v1", r.Header.Get("Idempotency-Key"), attachments.Hash(raw)})
						if recorded != attachments.Hash(material) {
							t.Error("recorded digest does not cover the outgoing key and body")
						}
					default:
						t.Error("HTTP before confirmed registration")
					}
				}
				if err := json.Unmarshal(raw, &b); err != nil {
					t.Error(err)
				}
				got <- b
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(api.Accepted{SessionID: uuid.New(), RunID: uuid.New(), MessageID: uuid.New()})
			}))
			defer server.Close()
			client, err := New(config.Config{Orpheus: config.Endpoint{BaseURL: server.URL}, MaxRequestBytes: 1 << 20}, "synthetic")
			if err != nil {
				t.Fatal(err)
			}
			if os.Geteuid() != 0 {
				// Real protected files are also exercised in the root-owned Linux run.
				client.reportCard = func() (reportjob.Card, error) { return card, nil }
				client.methodApprovals = reportjob.MethodApprovals{
					First:  func(reportjob.Card) (reportjob.MethodApproval, error) { return first, nil },
					Second: func(reportjob.Card, reportjob.MethodApproval) (reportjob.SecondApproval, error) { return second, nil },
					Chained: func(_ reportjob.Card, prior *reportjob.MethodRevision) (reportjob.ChainedApproval, error) {
						if prior.Approval == third.Digest() {
							return approved, nil
						}
						if prior.Approval != second.Digest() {
							return reportjob.ChainedApproval{}, errors.New("unknown predecessor")
						}
						return third, nil
					},
				}
			}
			recordedAuthority := 0
			client.authoritySubmit = func(_ context.Context, c reportjob.Card, stage reportjob.Stage, v reportjob.PublicationEvent) error {
				recordedAuthority++
				if c != card || task.ReportJob == nil || v != (reportjob.PublicationEvent{Stage: stage.Number, Run: predecessor, Invocation: selected.String(), Former: task.ReportJob.PreviousInvocationID.String(), Digest: task.ReportJob.BindingSHA256, Action: "job-submit", Connector: task.Delivery.Connector, Source: task.Delivery.Source}) {
					t.Fatal("incorrect authority dispatch identity")
				}
				return nil
			}
			client.methodSubmit = func(_ context.Context, expected reportjob.Card, stage reportjob.Stage, invocation, digest string) error {
				if stage.MethodSubmitPredecessor() == "" || expected != card || stage.Method.Approval != tc.method.Approval || invocation != selected.String() {
					t.Error("wrong report registration")
				}
				if tc.name == "registration-unavailable" {
					return errors.New("synthetic persistence failure")
				}
				registered <- digest
				return nil
			}
			if task.ReportJob != nil {
				if _, err := client.Submit(t.Context(), wf, e, []conversation.InputMessage{{Text: "changed after sealing"}}, "", "", predecessor); err == nil || len(got) != 0 {
					t.Fatal("different worker input reached Core")
				}
				ordinary := e
				ordinary.Report = nil
				if _, err := client.Submit(t.Context(), wf, ordinary, []conversation.InputMessage{{Text: task.Text}}, "", "", predecessor); err == nil || len(got) != 0 {
					t.Fatal("ordinary input used report authority")
				}
			}
			accepted, err := client.Submit(t.Context(), wf, e, []conversation.InputMessage{{Text: task.Text}}, "", "", predecessor)
			if tc.change != nil || tc.name == "registration-unavailable" || tc.name == "v3-first-stage-retry" {
				if err == nil || len(got) != 0 {
					t.Fatalf("altered report reached HTTP or returned success: %v", err)
				}
				return
			}
			if err != nil || accepted.RunID == "" || len(got) != 1 {
				t.Fatalf("expected exactly one accepted HTTP submission: %v", err)
			}
			if (task.ReportJob != nil && task.ReportJob.PreviousInvocationID != nil) != (recordedAuthority == 1) {
				t.Fatal("missing or unexpected report authority dispatch")
			}
			body := <-got
			wantServices := wf.Services
			if task.ReportJob != nil && source == "my" {
				wantServices = []string{"kord"}
				if body.Configuration.Sandbox.EnvFrom == nil || len(*body.Configuration.Sandbox.EnvFrom) != 0 {
					t.Fatal("single-source session retained unrelated workflow environment")
				}
			} else if body.Configuration.Sandbox.EnvFrom == nil || !slices.Equal(*body.Configuration.Sandbox.EnvFrom, wf.EnvFrom) {
				t.Fatal("unrelated source lost its workflow environment")
			}
			if body.AccessContext == nil || body.AccessContext.Assignment == nil ||
				!slices.Equal(*body.AccessContext.Assignment, *e.AccessContext.Assignment) {
				t.Fatal("changed signed source assignment")
			}
			if body.Configuration.Sandbox.Services == nil || !slices.Equal(*body.Configuration.Sandbox.Services, wantServices) {
				t.Fatalf("expected services %v for report session", wantServices)
			}
			if body.Env == nil || (*body.Env)["MM_REPORT_METHOD_SHA256"] != tc.method.To || (*body.Env)["MM_REPORT_CAPABILITY"] == "" || body.AccessContext == nil || body.AccessContext.InvocationID != selected || body.AllowMultipleRuns == nil || *body.AllowMultipleRuns {
				t.Fatal("wrong method, grant or session contract sent to Core")
			}
		})
	}
}
