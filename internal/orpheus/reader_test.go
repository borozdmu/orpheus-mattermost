package orpheus

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

type replyTransport func(*http.Request) (*http.Response, error)

func (f replyTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func testReplyRequest(t *testing.T, task agentcontract.Assignment) {
	t.Helper()
	secret := strings.Repeat("x", 32)
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", secret)
	task.Confirmation.ObservedAt = time.Now().UTC()
	if err := task.Seal(secret); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	r := task.MattermostReply
	k := conversation.Key{Source: task.Delivery.Source, Channel: r.OriginChat, Root: r.OriginThread, Workflow: agentcontract.CounselWorkflow}
	w := config.Workflow{ID: k.Workflow, AgentID: "counsel", Profile: "default", Instructions: "PRIVATE_GROUP_ONLY", SandboxTemplate: "test", Services: []string{"kord", "other"}, EnvFrom: []string{"GROUP"}, Access: &config.Access{}, ParticipantRouting: true}
	ctx := &api.AccessContext{Subject: api.AccessSubject{ID: task.Author.ID, Namespace: task.Author.Namespace}, InvocationID: task.InvocationID, Assignment: new(json.RawMessage(raw)), ScopeContext: task.ProviderContext, AllowedInputSubjects: new([]api.AccessSubject{}), ContextObservedAt: task.Confirmation.ObservedAt}
	env := conversation.Envelope{Schema: 1, Kind: "initial", SingleReply: true, Anchor: r.OriginMessage, Source: k.Source, Root: k.Root, Channel: k.Channel, Workflow: k.Workflow, TriggerIDs: []string{r.OriginMessage}, AccessContext: ctx}
	msgs := []conversation.InputMessage{{PostID: env.Anchor, Text: task.Text, Subject: ctx.Subject}}
	seen := 0
	h := &http.Client{Transport: replyTransport(func(req *http.Request) (*http.Response, error) {
		seen++
		defer func() { _ = req.Body.Close() }()
		b, readErr := io.ReadAll(req.Body)
		id := uuid.MustParse(req.Header.Get("Idempotency-Key"))
		if readErr != nil || req.Method != "POST" || req.URL.Path != "/api/v1/sessions" || id.String() != k.Operation(env.Anchor, "session", k.External(), "") ||
			!agentcontract.VerifyAssignmentRequest(secret, req.URL.Path, id, sha256.Sum256(b), req.Header.Get(agentcontract.AssignmentRequestHeader)) {
			t.Fatal("missing or invalid signature")
		}
		var body api.CreateSession
		if json.Unmarshal(b, &body) != nil || body.AllowMultipleRuns == nil || *body.AllowMultipleRuns || body.Configuration.Agent.Instructions != nil || body.Configuration.Hooks != nil || body.Env == nil || body.EnvFrom == nil || len(*body.Env)+len(*body.EnvFrom) > 0 ||
			*body.Namespace != k.Namespace() || *body.ExternalKey != k.External() || len(body.Messages) != 1 || body.Messages[0].Text != task.Text || *body.Messages[0].ExternalKey != k.MessageKey(env.Anchor) || strings.Contains(string(b), "PRIVATE_GROUP_ONLY") {
			t.Fatal("session not isolated")
		}
		var services []string
		if r.Mode == "author_dm" {
			services = []string{"kord"}
		}
		sb := body.Configuration.Sandbox
		if sb.Services == nil || !slices.Equal(*sb.Services, services) || len(*sb.EnvFrom)+len(*sb.Env) > 0 {
			t.Fatal("services or environment inherited")
		}
		return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	cl, err := api.NewClient("https://core.invalid", api.WithHTTPClient(h))
	if err != nil {
		t.Fatal(err)
	}
	c := Client{api: cl, Config: config.Config{MaxRequestBytes: 1 << 20}}
	submit := func(ctx context.Context, sid string) error {
		_, err := c.Submit(ctx, w, env, msgs, sid, "", "")
		return err
	}
	if err = submit(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if submit(t.Context(), uuid.NewString()) == nil {
		t.Fatal("resumed group session")
	}
	msgs[0].Text += " different"
	if submit(t.Context(), "") == nil || seen != 1 {
		t.Fatal("transmitted changed text")
	}
}

func TestReaderSignedSession(t *testing.T) {
	actor := agentcontract.Principal{ID: strings.Repeat("a", 26), PrincipalID: "42", Namespace: "mattermost:" + agentcontract.CounselWorkflow}
	for _, mode := range []string{"public_text", "author_dm"} {
		t.Run(mode, func(t *testing.T) {
			r := &agentcontract.MattermostReply{Mode: mode, OriginChat: strings.Repeat("b", 26), OriginThread: strings.Repeat("t", 26), OriginMessage: strings.Repeat("m", 26)}
			d := agentcontract.Route{Source: strings.Repeat("a", 32), Connector: "mattermost", Chat: r.OriginChat, Thread: r.OriginThread, Message: r.OriginMessage}
			v := agentcontract.Audience{Instance: "https://synthetic.invalid", ChannelID: d.Chat, ChannelType: "P", Kind: "public_text"}
			if mode == "author_dm" {
				d.Chat = strings.Repeat("d", 26)
				d.Thread = ""
				v.ChannelID = d.Chat
				v.ChannelType = "D"
				v.Kind = "exact"
				v.Complete = true
			}
			testReplyRequest(t, agentcontract.Assignment{Schema: agentcontract.Version, InvocationID: r.Invocation(d.Source), Author: actor, Readers: []agentcontract.Principal{actor}, Agent: "counsel", Audience: v, Delivery: d, DeliveryJournal: true, Text: "Example", MattermostReply: r, Confirmation: agentcontract.Confirmation{Revision: "v1:" + strings.Repeat("f", 64)}, ProviderContext: map[string]json.RawMessage{"agent_id": json.RawMessage(`"counsel"`), "policy_space_id": json.RawMessage(`"members"`)}})
		})
	}
}

func TestReaderSignedClaim(t *testing.T) {
	key := strings.Repeat("z", 32)
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", key)
	sid, rid, attempt := uuid.New(), uuid.New(), uuid.New()
	textHash := strings.Repeat("a", 64)
	requests := 0
	h := &http.Client{Transport: replyTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		defer func() { _ = req.Body.Close() }()
		raw, err := io.ReadAll(req.Body)
		var update api.DeliveryUpdate
		if err != nil || json.Unmarshal(raw, &update) != nil || update.Action != "claim" || update.TextSHA256 == nil || *update.TextSHA256 != textHash ||
			req.URL.Path != agentcontract.DeliveryPath(sid, rid) || req.Header.Get("Idempotency-Key") != attempt.String() ||
			!agentcontract.VerifyAssignmentRequest(key, req.URL.Path, attempt, sha256.Sum256(raw), req.Header.Get(agentcontract.AssignmentRequestHeader)) {
			t.Fatal("unsigned claim")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"send":false}`))}, nil
	})}
	cl, err := api.NewClient("https://core.invalid", api.WithHTTPClient(h))
	if err != nil {
		t.Fatal(err)
	}
	c := Client{api: cl}
	decision, err := c.RecordDelivery(t.Context(), sid.String(), rid.String(), attempt, api.DeliveryUpdate{Action: "claim", PartID: strings.Repeat("1", 64), Parts: 1, TextSHA256: &textHash})
	if err != nil || decision.Send || requests != 1 {
		t.Fatalf("claim verification failed: %v", err)
	}
}
