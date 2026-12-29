package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
	api "github.com/orpheus-agents/orpheus/client"
)

const traceReply = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
const traceSecret = "PRIVATE_PAYLOAD_DO_NOT_LOG"

type traceCapture struct {
	bytes.Buffer
}

func captureTrace(t *testing.T, e *Engine) *traceCapture {
	t.Helper()
	buf := new(traceCapture)
	e.logger = slog.New(slog.NewJSONHandler(&buf.Buffer, nil))
	t.Cleanup(func() {
		for _, s := range []string{"ORIGINAL_REQUEST_BODY", traceSecret, "private@example.org", "@orpheus", strings.Repeat("x", 32)} {
			if strings.Contains(buf.String(), s) {
				t.Error("trace exposed confidential data")
			}
		}
	})
	return buf
}

func (b *traceCapture) count(t *testing.T, id, stage, result, reason string) (int, map[string]string) {
	t.Helper()
	var match map[string]string
	n := 0
	for line := range strings.Lines(b.String()) {
		var m map[string]string
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		if m["msg"] == "access_refusal" {
			continue
		}
		for key := range m {
			switch key {
			case "time", "level", "msg", "transport", "bot_id", "chat_id", "root_id", "message_id", "run_id", "reply_id", "stage", "result", "reason", "answer_part", "answer_parts", "journal":
			case "member_issue":
				if m["stage"] != "route" || m["result"] != "failed" || m["reason"] != "member_unconfirmed" {
					t.Fatal("member diagnostic on unrelated event")
				}
			default:
				t.Fatalf("unexpected trace field %q", key)
			}
		}
		if _, err := time.Parse(time.RFC3339Nano, m["time"]); err != nil || m["msg"] != "message_trace" || m["transport"] != "mattermost" || m["chat_id"] == "" || m["root_id"] == "" || m["bot_id"] == "" {
			t.Fatal("missing trace identifiers or timestamp")
		}
		if m["message_id"] == id && m["stage"] == stage && m["result"] == result && m["reason"] == reason {
			n++
			match = m
		}
	}
	return n, match
}
func (b *traceCapture) one(t *testing.T, id, stage, result, reason string) map[string]string {
	t.Helper()
	n, m := b.count(t, id, stage, result, reason)
	if n != 1 {
		t.Fatalf("expected one %s/%s/%s, got %d", stage, result, reason, n)
	}
	return m
}

func TestMessageTraceSkipBeforeProvider(t *testing.T) {
	e, api, mm, _, k := fixture(t)
	log := captureTrace(t, e)
	e.Config.Workflows[0].StartOnMention = new(true)
	r := Runtime{Engine: e, cfg: e.Config, channels: map[string]mattermost.Channel{k.Channel: {ID: k.Channel, Type: "O"}}, jobs: map[conversation.Key]*scheduled{}}
	p := mm.posts[0]
	p.RootID, p.ID, p.Message = k.Root, traceReply, traceSecret
	r.event(mattermost.Event{Post: p})
	got := log.one(t, p.ID, "received", "seen", "websocket")
	if got["root_id"] != k.Root || got["bot_id"] != mm.bot || got["chat_id"] != k.Channel {
		t.Fatal("thread identity lost")
	}
	log.one(t, p.ID, "route", "skipped", "no_trigger")
	if len(r.jobs) != 0 || len(api.submitted) != 0 || strings.Contains(log.String(), "provider") {
		t.Fatal("skipped post reached admission")
	}
	p.Message = "@orpheus " + traceSecret
	r.event(mattermost.Event{Post: p})
	log.one(t, p.ID, "queue", "waiting", "queued")
	if len(r.jobs) != 1 {
		t.Fatal("new mention missing")
	}
}

func TestMessageTraceDenialBeforeSubmission(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	buf := captureTrace(t, e)
	w.Access.ScopeContext["agent_id"] = "finance"
	w.Access.VerifyAccountCards = true
	srv := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var call struct {
			ID string `json:"request_id"`
		}
		if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
			t.Error(err)
			return
		}
		_ = json.NewEncoder(out).Encode(map[string]any{"ok": true, "request_id": call.ID, "result": false})
	}))
	defer srv.Close()
	prev := accountDirectoryHTTP
	accountDirectoryHTTP = srv.Client()
	t.Cleanup(func() { accountDirectoryHTTP = prev })
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", srv.URL)
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_TOKEN", strings.Repeat("x", 32))
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil || len(a.attempts) > 0 {
		t.Fatal("directory refusal did not stop admission")
	}
	buf.one(t, key.Root, "provider", "denied", "audience")
	buf.one(t, key.Root, "route", "failed", "audience_unconfirmed")
}

func TestMessageTraceCoreDenialIsNotAnswer(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	e.API = refuseThread{a}
	e.Config.AccessNoticesFrom = time.UnixMilli(1000)
	buf := captureTrace(t, e)
	for range 2 {
		if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
			t.Fatal(err)
		}
	}
	if mm.calls != 0 || privateEvents(t, buf) != 1 || strings.Contains(buf.String(), `"reason":"answer"`) {
		t.Fatal("refusal published, repeated or mistaken for a successful answer")
	}
}

func TestMessageTraceBatchAndReply(t *testing.T) {
	e, api, mm, _, key := fixture(t)
	buf := captureTrace(t, e)
	mm.email = "private@example.org"
	mm.posts = append(mm.posts, mattermost.Post{ID: traceReply, RootID: key.Root, ChannelID: key.Channel, UserID: mm.posts[0].UserID, Message: "@orpheus " + traceSecret, CreateAt: mm.posts[0].CreateAt})
	w := e.Config.Workflows[0]
	step := func() {
		t.Helper()
		if err := e.Thread(t.Context(), w, key, mattermost.Channel{ID: key.Channel, Type: "O"}, true); err != nil {
			t.Fatal(err)
		}
	}
	step()
	if len(api.submitted) != 1 || len(api.submitted[0].Envelope.TriggerIDs) != 2 {
		t.Fatal("expected a batch with both mentions")
	}
	s := &api.snapshot.Sessions[0]
	r := &s.Runs[0]
	r.Status = "completed"
	r.FinalMessageID = uuid.NewString()
	s.Messages = append(s.Messages, conversation.Message{ID: r.FinalMessageID, RunID: r.ID, Role: "assistant", Kind: "answer", Text: traceSecret, Position: len(s.Messages)})
	step()
	step()
	if mm.calls != 1 {
		t.Fatal("duplicate response")
	}
	for _, id := range []string{key.Root, traceReply} {
		accepted := buf.one(t, id, "run", "started", "core_accepted")
		end := buf.one(t, id, "run", "completed", "run_completed")
		answer := buf.one(t, id, "delivery", "sent", "answer")
		if accepted["run_id"] != r.ID || end["run_id"] != r.ID || answer["run_id"] != r.ID || answer["reply_id"] != mm.posts[2].ID || answer["root_id"] != key.Root {
			t.Fatal("lost input to answer link")
		}
	}
}

type traceBrokenMM struct {
	*fakeSource
	err error
}

func (f traceBrokenMM) Create(context.Context, mattermost.CreatePost) (mattermost.Post, error) {
	return mattermost.Post{}, f.err
}

func TestMessageTraceDeliveryFailure(t *testing.T) {
	for _, tc := range []struct {
		reason, result string
		err            error
	}{{"send_rejected", "failed", &mattermost.HTTPError{Status: 403}}, {"send_unconfirmed", "uncertain", errors.New(traceSecret)}} {
		t.Run(tc.reason, func(t *testing.T) {
			e, a, mm, _, key := fixture(t)
			buf := captureTrace(t, e)
			e.MM = traceBrokenMM{mm, tc.err}
			ch := mattermost.Channel{ID: key.Channel, Type: "O"}
			w := e.Config.Workflows[0]
			if err := e.Thread(t.Context(), w, key, ch, true); err != nil {
				t.Fatal(err)
			}
			r := &a.snapshot.Sessions[0].Runs[0]
			r.Status, r.ErrorMessage = "failed", traceSecret
			if err := e.Thread(t.Context(), w, key, ch, true); err == nil {
				t.Fatal("delivery did not fail")
			}
			buf.one(t, key.Root, "run", "failed", "run_failed")
			m := buf.one(t, key.Root, "delivery", tc.result, tc.reason)
			if m["reply_id"] != "" || m["run_id"] != r.ID || strings.Contains(buf.String(), `"result":"sent"`) {
				t.Fatal("delivery wrongly confirmed")
			}
		})
	}
}

func TestMessageTraceMissingAnswerPart(t *testing.T) {
	e, core, mm, _, key := fixture(t)
	log := captureTrace(t, e)
	trace := e.trace(key, key.Root)
	trace.run = uuid.NewString()
	parts := delivery.Parts(key, uuid.NewString(), trace.run, uuid.NewString(), strings.Repeat(traceSecret, 6), conversation.Render{Version: 2, MaxChars: len([]rune(traceSecret))}, nil)
	if len(parts) != 6 {
		t.Fatal("expected six parts")
	}
	p := delivery.Publisher{Key: key, BotID: mm.bot, MM: mm, Journal: core, Observe: trace.observe}
	ctx := t.Context()
	if err := p.Publish(ctx, parts[0]); err != nil {
		t.Fatal(err)
	}
	p.MM = traceBrokenMM{mm, errors.New(traceSecret)}
	if err := p.Publish(ctx, parts[1]); !errors.Is(err, delivery.ErrUnconfirmed) {
		t.Fatalf("lost response: %v", err)
	}
	event := log.one(t, key.Root, "delivery", "uncertain", "send_unconfirmed")
	if event["answer_part"] != "2" || event["answer_parts"] != "6" || event["reply_id"] != "" {
		t.Fatalf("wrong pending part: %v", event)
	}
	// A fresh publisher sees the journal but no post yet. It must not
	// retry the send, log another failure or publish a separate notice.
	next := delivery.Publisher{Key: key, BotID: mm.bot, MM: mm, Journal: core, Observe: trace.observe, Attempts: p.Attempts}
	if err := next.Publish(ctx, parts[1]); !errors.Is(err, delivery.ErrUnconfirmed) || mm.calls != 1 {
		t.Fatal("replayed unconfirmed delivery")
	}
	log.one(t, key.Root, "delivery", "uncertain", "send_unconfirmed")
	// Make the missing receipt visible on the next thread read.
	part := parts[1]
	post, err := mm.Create(ctx, mattermost.CreatePost{ChannelID: key.Channel, RootID: key.Root, Message: part.Text, Props: map[string]any{delivery.Property: part.Receipt}})
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := next.Publish(ctx, part); err != nil {
		t.Fatal(err)
	}
	n, restored := log.count(t, key.Root, "delivery", "sent", "answer")
	if n != 2 || restored["reply_id"] != post.ID || restored["answer_part"] != "2" || restored["answer_parts"] != "6" || mm.calls != 2 {
		t.Fatal("receipt did not confirm the same part exactly once")
	}
	for _, remaining := range parts[2:] {
		if err := next.Publish(ctx, remaining); err != nil {
			t.Fatal(err)
		}
	}
	if n, last := log.count(t, key.Root, "delivery", "sent", "answer"); n != 6 || last["answer_part"] != "6" || mm.calls != 6 {
		t.Fatal("unexpected parts or extra post")
	}
}

type traceLostJournalReply struct {
	*fakeAPI
	saved api.DeliveryAttempt
}

func (j *traceLostJournalReply) RecordDelivery(ctx context.Context, sid, run string, id uuid.UUID, update api.DeliveryUpdate) (api.DeliveryDecision, error) {
	d, err := j.fakeAPI.RecordDelivery(ctx, sid, run, id, update)
	if update.Part == 1 && update.Action == "receipt_verified" {
		j.saved = d.Attempt
		return api.DeliveryDecision{}, errors.New(traceSecret)
	}
	return d, err
}

func TestMessageTraceLostJournalReply(t *testing.T) {
	e, core, mm, _, key := fixture(t)
	log := captureTrace(t, e)
	trace := e.trace(key, key.Root)
	trace.run = uuid.NewString()
	parts := delivery.Parts(key, uuid.NewString(), trace.run, uuid.NewString(), strings.Repeat(traceSecret, 6), conversation.Render{Version: 2, MaxChars: len([]rune(traceSecret))}, nil)
	j := &traceLostJournalReply{fakeAPI: core}
	p := delivery.Publisher{Key: key, BotID: mm.bot, MM: mm, Journal: j, Observe: trace.observe}
	ctx := t.Context()
	if err := p.Publish(ctx, parts[0]); err != nil {
		t.Fatal(err)
	}
	if err := p.Publish(ctx, parts[1]); !errors.Is(err, delivery.ErrUnconfirmed) || mm.calls != 2 || j.saved.Status != "confirmed" {
		t.Fatalf("journal response loss: %v", err)
	}
	// Mattermost already returned a matching post. The publisher must still
	// stop, but the operator should see which system did not acknowledge.
	n, last := log.count(t, key.Root, "delivery", "sent", "answer")
	if n != 2 || last["answer_part"] != "2" || last["journal"] != "unconfirmed" || last["reply_id"] != *j.saved.ReplyID {
		t.Fatal("verified Mattermost post lost with Core response")
	}
	next := delivery.Publisher{Key: key, BotID: mm.bot, MM: mm, Journal: j, Observe: trace.observe, Attempts: []api.DeliveryAttempt{p.Attempts[0], j.saved}}
	for range 2 {
		if err := next.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		for _, part := range parts {
			if err := next.Publish(ctx, part); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n, last := log.count(t, key.Root, "delivery", "sent", "answer"); n != 6 || last["answer_part"] != "6" || last["journal"] != "" || mm.calls != 6 {
		t.Fatal("lost or repeated a verified post on replay")
	}
}

func TestMessageTraceExcludesUntrustedFieldsAndContext(t *testing.T) {
	e, _, _, _, key := fixture(t)
	buf := captureTrace(t, e)
	env := conversation.Envelope{Root: key.Root, Channel: key.Channel, TriggerIDs: []string{traceReply}, ContextIDs: []string{key.Root}}
	trace := e.outputTrace(env, conversation.Session{}, traceSecret)
	trace.log(submissionResult(traceSecret))
	trace.delivered("answer", traceSecret, true, nil)
	e.trace(key, traceSecret).log("route", "failed", "routing_error")
	buf.one(t, traceReply, "run", "uncertain", "submission_unconfirmed")
	buf.one(t, traceReply, "delivery", "uncertain", "send_unconfirmed")
	if strings.Count(buf.String(), "\n") != 2 {
		t.Fatal("invalid id or context treated as trigger")
	}
}
func TestMessageTraceChannelBeforeDirectory(t *testing.T) {
	for _, tc := range []struct {
		flag   mattermost.ChannelSharing
		reason string
	}{{mattermost.SharedChannel, "shared_channel"}, {"", "sharing_unknown"}} {
		t.Run(tc.reason, func(t *testing.T) {
			e, a, mm, _, key, w := protectedFixture(t)
			buf := captureTrace(t, e)
			mm.channel.Shared = tc.flag
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil {
				t.Fatal("unconfirmed channel not rejected")
			}
			buf.one(t, key.Root, "route", "failed", tc.reason)
			if len(a.attempts) > 0 || strings.Contains(buf.String(), `"stage":"provider"`) {
				t.Fatal("channel check was attributed to Provider")
			}
		})
	}
}

func TestMessageTraceWaitingForCapacity(t *testing.T) {
	e, a, mm, _, key, w := protectedFixture(t)
	buf := captureTrace(t, e)
	e.Reserve = func(conversation.Key, config.Workflow) bool { return false }
	if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
		t.Fatal(err)
	}
	buf.one(t, key.Root, "queue", "waiting", "capacity")
	if len(a.attempts) > 0 || mm.calls != 0 {
		t.Fatal("capacity wait submitted or delivered a request")
	}
}

func TestMessageTraceProtectedErrorClass(t *testing.T) {
	if strings.Contains(errorClass(&orpheus.Error{Code: traceSecret}), traceSecret) {
		t.Fatal("remote error leaked through existing failure log")
	}
}

func TestMessageTraceClarificationLink(t *testing.T) {
	e, _, _, _, key := fixture(t)
	buf := captureTrace(t, e)
	env := input("initial")
	env.Root, env.Channel = key.Root, key.Channel
	env.TriggerIDs = []string{key.Root}
	followUp := env
	followUp.TriggerIDs = []string{traceReply}
	followUp.Kind = "clarification"
	id := uuid.NewString()
	s := conversation.Session{Messages: []conversation.Message{
		{Role: "user", RunID: id, Metadata: testMetadata(followUp), Delivery: "delivered"},
		{Role: "user", RunID: uuid.NewString(), Metadata: testMetadata(followUp), Delivery: "delivered"},
	}}
	e.outputTrace(env, s, id).delivered("answer", strings.Repeat("x", 26), true, nil)
	for _, post := range []string{key.Root, traceReply} {
		answer := buf.one(t, post, "delivery", "sent", "answer")
		if answer["run_id"] != id {
			t.Fatal("clarification lost its run")
		}
	}
}

func TestMessageTraceStoppedReportIsOnlyANotice(t *testing.T) {
	e, _, _, _, key := fixture(t)
	log := captureTrace(t, e)
	trace := e.trace(key, traceReply)
	trace.run = uuid.NewString()
	reply := strings.Repeat("s", 26)
	trace.observe(delivery.Receipt{MessageID: "report-stop:" + trace.run}, reply, true, nil)
	m := log.one(t, traceReply, "delivery", "sent", "run_notice")
	if m["reply_id"] != reply || m["run_id"] != trace.run || strings.Count(log.String(), "\n") != 1 {
		t.Fatal("stop notice confused with report")
	}
}

func TestMessageTraceReportCheckpointsAreProgress(t *testing.T) {
	r := delivery.Receipt{MessageID: "report:job:1", ReportJob: "job", ReportPosition: 10}
	if deliveryKind(r) != "progress" {
		t.Fatal("checkpoint counted as final report")
	}
	r.ReportPosition = 0
	if deliveryKind(r) != "report" {
		t.Fatal("final report not recognized")
	}
}

func TestMessageTraceReportHistoryDoesNotAnnounceCompletion(t *testing.T) {
	e, _, mm, _, key := fixture(t)
	log := captureTrace(t, e)
	env := input("initial")
	env.Root, env.Channel, env.Source, env.Workflow = key.Root, key.Channel, key.Source, key.Workflow
	env.Anchor, env.TriggerIDs = traceReply, []string{traceReply}
	env.Report = &reportjob.Stage{Job: uuid.NewString(), Number: 1}
	run := conversation.Run{ID: uuid.NewString(), SessionID: uuid.NewString(), Status: "completed"}
	session := conversation.Session{ID: run.SessionID, Messages: []conversation.Message{
		{Role: "user", RunID: run.ID, Metadata: testMetadata(env), Delivery: "delivered"},
	}}
	p := &delivery.Publisher{MM: mm, Key: key, BotID: e.Bot.ID}
	replay := func() {
		t.Helper()
		if err := e.publish(t.Context(), p, session, run, e.Config.Workflows[0]); err != nil {
			t.Fatal(err)
		}
	}
	replay()
	replay()
	if log.Len() != 0 || mm.calls != 0 {
		t.Fatal("history emitted a fresh report event")
	}
	part := delivery.Parts(key, run.SessionID, run.ID, "report-stop:"+run.ID, traceSecret, env.Render, nil)[0]
	tr := e.trace(key, traceReply)
	tr.run = run.ID
	p.Observe = tr.observeReport(run)
	for range 2 {
		if err := p.PublishOnce(t.Context(), part); err != nil {
			t.Fatal(err)
		}
	}
	replay()
	log.one(t, traceReply, "run", "completed", "run_completed")
	log.one(t, traceReply, "delivery", "sent", "run_notice")
	if mm.calls != 1 || strings.Count(log.String(), "\n") != 2 {
		t.Fatal("replayed a report completion or a delivery")
	}
}

func candidate(p mattermost.Post, ch mattermost.Channel, w config.Workflow, bot mattermost.User, autoContinueFrom time.Time) bool {
	return candidateSkip(p, ch, w, bot, autoContinueFrom) == ""
}

func TestMessageTraceReplaySkipOnce(t *testing.T) {
	e, _, mm, _, key := fixture(t)
	log := captureTrace(t, e)
	e.API = &runtimeAPI{}
	e.MM = runtimeSource{mm, key.Channel}
	e.SourceID = key.Source
	e.Config.Workflows[0].StartOnMention = new(true)
	r := Runtime{Engine: e, Logger: e.logger, cfg: e.Config, jobs: map[conversation.Key]*scheduled{},
		scanned: map[string]time.Time{}, discovered: map[string]time.Time{}, digests: map[conversation.Key]string{},
		channels: map[string]mattermost.Channel{key.Channel: {ID: key.Channel, Type: "O"}}}
	scan := func() {
		r.scanned[key.Channel] = time.Time{}
		r.scan(t.Context(), e.Config, nil, r.epoch)
		if !r.ready.Load() {
			t.Fatal("synthetic replay failed")
		}
	}
	root := mm.posts[0]
	root.Message = traceSecret
	reply := root
	reply.RootID, reply.ID = key.Root, traceReply
	own := root
	own.ID, own.UserID = "eeeeeeeeeeeeeeeeeeeeeeeeee", e.Bot.ID
	mm.posts = []mattermost.Post{root, reply, own}
	r.event(mattermost.Event{Post: root})
	scan()
	scan()
	r.event(mattermost.Event{Post: reply})
	log.one(t, root.ID, "received", "seen", "websocket")
	log.one(t, root.ID, "route", "skipped", "no_trigger")
	record := log.one(t, reply.ID, "received", "seen", "replay")
	log.one(t, reply.ID, "route", "skipped", "no_trigger")
	if record["root_id"] != root.ID || strings.Contains(log.String(), own.ID) || strings.Contains(log.String(), "provider") || len(r.jobs) != 0 || strings.Count(log.String(), "message_trace") != 4 {
		t.Fatal("replay duplicated a skip, routed a passive post, or lost its root")
	}
	mm.posts[1].Message = "@orpheus " + traceSecret
	mm.posts[1].EditAt = reply.CreateAt + 1
	scan()
	if len(r.jobs) != 1 || r.jobs[key] == nil || len(r.jobs[key].traceIDs) != 1 || r.jobs[key].traceIDs[0] != reply.ID {
		t.Fatal("a new mention was swallowed by diagnostic state")
	}
}

func TestMessageTraceMemberUnconfirmed(t *testing.T) {
	id, other := strings.Repeat("n", 26), strings.Repeat("q", 26)
	for _, tc := range []struct {
		issue     string
		expectBot bool
		user      mattermost.User
	}{
		{"id_mismatch", false, mattermost.User{ID: other, DeleteAt: 1, IsBot: true}},
		{"deleted", false, mattermost.User{ID: id, DeleteAt: 1, IsBot: true}},
		{"expected_human_got_bot", false, mattermost.User{ID: id, IsBot: true}},
		{"expected_bot_got_human", true, mattermost.User{ID: id}},
	} {
		t.Run(tc.issue, func(t *testing.T) {
			e, core, mm, box, key, _ := protectedFixture(t)
			w := skillWorkflow(t, "counsel", "original", "", "", mm)
			e.SourceID = w.Mattermost.Source(e.Bot.ID)
			key.Source, key.Workflow = e.SourceID, w.ID
			if tc.expectBot {
				w.Access.ServiceRecipient = id
			}
			user := tc.user
			user.Username, user.Email = traceSecret, "private@example.org"
			mm.users = map[string]mattermost.User{id: user}
			mm.audience = append(mm.audience, id)
			log := captureTrace(t, e)
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err == nil || err.Error() != "unconfirmed audience identity" || len(core.attempts) != 0 || box.prepared != 0 {
				t.Fatal("admission changed")
			}
			n, row := log.count(t, key.Root, "route", "failed", "member_unconfirmed")
			if n != 1 || row["member_issue"] != tc.issue || strings.Count(log.String(), `"member_issue"`) != 1 {
				t.Fatal("missing, wrong or repeated member diagnostic")
			}
			if strings.Contains(log.String(), id) || strings.Contains(log.String(), other) {
				t.Fatal("member ID in trace")
			}
		})
	}
}
