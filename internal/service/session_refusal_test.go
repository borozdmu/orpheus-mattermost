package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

func refusedRun(t *testing.T, p pending) api.SessionRefusal {
	t.Helper()
	env := p.Envelope
	a, err := agentcontract.Decode(*env.AccessContext.Assignment)
	if err != nil {
		t.Fatal(err)
	}
	r := api.SessionRefusal{
		Anchor: env.Anchor, Revision: env.Revision, RequestKey: uuid.MustParse(env.Key().Operation(env.Anchor, "run", p.Session, p.Predecessor)),
		InvocationID: a.InvocationID, AssignmentDigest: a.Confirmation.Digest, Predecessor: uuid.MustParse(p.Predecessor),
		InputHash: attachments.Hash([]byte(joinedInput(p.Messages))), ObservedAt: a.Confirmation.ObservedAt, ExpiresAt: a.Confirmation.ObservedAt.Add(time.Minute),
	}
	for _, v := range env.Versions {
		if slices.Contains(env.TriggerIDs, v.ID) {
			r.Versions = append(r.Versions, api.RefusedVersion{ID: v.ID, EditAt: v.EditedAt, Sha256: v.Hash})
		}
	}
	return r
}

func TestSessionRefusal(t *testing.T) {
	for _, tc := range []string{
		"same process", "restart", "lost acceptance", "lost redemption", "conflict", "unknown", "capacity", "missing", "consumed", "duplicate",
		"missing source", "source still ready",
		"unrelated thread", "stale predecessor", "unconfirmed source", "single use", "cancelled", "key", "invocation", "digest", "timestamp",
		"expired", "revision", "version", "text", "edited", "author", "readers", "membership unavailable", "directory denied",
		"history file changed", "expired original", "file removed", "queued", "other message", "receipt swapped"} {
		t.Run(tc, func(t *testing.T) {
			e, a, mm, key, w := participantFollowUp(t, false)
			poll := func() error { return e.Thread(t.Context(), w, key, mm.channel, true) }
			a.failure = &orpheus.Error{Status: 409, Code: "session_unavailable"}
			if tc == "unknown" {
				a.failure = errors.New("response lost")
			}
			if tc == "capacity" {
				a.failure = &orpheus.Error{Status: 503, Code: "capacity_exhausted"}
			}
			if err := poll(); err == nil || len(a.attempts) != 2 || len(a.submitted) != 1 {
				t.Fatal("run did not race deletion", err)
			}
			original := a.attempts[1]
			s := &a.snapshot.Sessions[0]
			if original.Session != s.ID || original.Envelope.FileScripts != nil || len(original.Envelope.Request.Files) != 2 {
				t.Fatal("expected ordinary run with files")
			}
			s.SandboxState = "deleted"
			receipt := refusedRun(t, original)
			entries := []api.SessionRefusal{receipt}
			s.SessionRefusals = &entries
			r := &entries[0]
			reads := mm.reads
			idx := slices.IndexFunc(mm.posts, func(p mattermost.Post) bool { return p.ID == receipt.Anchor })
			if idx < 0 {
				t.Fatal("missing source post")
			}
			post := &mm.posts[idx]
			directory := accountDirectoryHTTP
			if tc != "same process" && tc != "missing" && tc != "unknown" && tc != "capacity" && tc != "missing source" && tc != "source still ready" {
				e = &Engine{Config: e.Config, MM: mm, API: a, Bot: e.Bot, SourceID: e.SourceID}
			}
			switch tc {
			case "missing source":
				a.snapshot.Sessions = nil
			case "source still ready":
				s.SandboxState = "ready"
			case "unknown", "missing", "capacity":
				s.SessionRefusals = nil
			case "receipt swapped":
				r.Anchor = strings.Repeat("a", 26)
			case "queued", "other message":
				r.Consumed = true
				at := int64(6000)
				if tc == "other message" {
					at = post.CreateAt
				}
				appendAccessPost(mm, key, strings.Repeat("t", 26), mm.audience[1], "@orpheus next question", at)
			case "consumed":
				r.Consumed = true
			case "duplicate":
				entries = append(entries, receipt)
			case "unrelated thread":
				s.ExternalKey = "other"
			case "stale predecessor":
				r.Predecessor = uuid.New()
			case "unconfirmed source":
				s.SandboxState = "ready"
			case "single use":
				s.AllowMultipleRuns = false
			case "cancelled":
				s.Latest().CancelRequested = true
			case "key":
				r.RequestKey = uuid.New()
			case "invocation":
				r.InvocationID = uuid.New()
			case "digest":
				r.AssignmentDigest = strings.Repeat("a", 64)
			case "timestamp":
				r.ObservedAt = r.ObservedAt.Add(-time.Millisecond)
			case "expired":
				r.ExpiresAt = time.Now().Add(-time.Millisecond)
			case "revision":
				r.Revision += "x"
			case "version":
				r.Versions[0].EditAt++
			case "text":
				r.InputHash = strings.Repeat("a", 64)
			case "edited":
				post.Message = "different question"
			case "author":
				post.UserID = strings.Repeat("n", 26)
			case "readers":
				mm.audience = append(mm.audience, strings.Repeat("n", 26))
			case "membership unavailable":
				mm.fail = true
			case "directory denied":
				accountDirectoryHTTP = &http.Client{Transport: localRoundTrip(func(r *http.Request) (*http.Response, error) {
					_ = r.Body.Close()
					return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				})}
			case "history file changed":
				mm.posts[0].EditAt++
			case "expired original":
				ass, err := agentcontract.Decode(*original.Envelope.AccessContext.Assignment)
				if err != nil {
					t.Fatal(err)
				}
				r.ObservedAt = time.Now().Add(-time.Hour)
				ass.Confirmation.ObservedAt = r.ObservedAt
				r.AssignmentDigest = ass.Digest()
			case "file removed":
				post.FileIDs = nil
			case "lost acceptance":
				a.lost = true
			case "lost redemption":
				a.failure = errors.New("no receipt")
			case "conflict":
				a.failure = &orpheus.Error{Status: 409, Code: "session_refusal_conflict"}
			}
			before := mm.calls
			err := poll()
			if tc == "missing source" {
				a.snapshot.Sessions = append(a.snapshot.Sessions, *s)
			}
			checkNotice := func(want string, attempts int) {
				t.Helper()
				for range 2 {
					if err := poll(); err != nil {
						t.Fatal(err)
					}
					e = &Engine{Config: e.Config, MM: mm, API: a, Bot: e.Bot, SourceID: e.SourceID}
				}
				last := mm.posts[len(mm.posts)-1]
				if mm.calls != before+1 || last.Message != want || last.UserID != mm.bot || last.ChannelID != key.Channel || last.RootID != key.Root ||
					len(a.attempts) != attempts || len(a.submitted) != 1 {
					t.Fatalf("refusal: attempts=%d submissions=%d notices=%d last=%q", len(a.attempts), len(a.submitted), mm.calls-before, last.Message)
				}
			}
			switch tc {
			case "same process", "restart", "lost acceptance":
				if (err != nil) != (tc == "lost acceptance") || len(a.attempts) != 3 || len(a.submitted) != 2 || len(a.snapshot.Sessions) != 2 || mm.reads <= reads {
					t.Fatal("no fresh session", err, len(a.attempts), len(a.submitted), mm.reads-reads)
				}
				got := a.submitted[1]
				env := got.Envelope
				if got.Session != "" || got.Run != "" || env.SessionRefusal == nil || env.SessionRefusal.SessionID.String() != s.ID || env.SessionRefusal.RequestKey != r.RequestKey || env.Request.PreviousIndex != "" || !slices.Equal(env.Request.Files, original.Envelope.Request.Files) || !sameSubmission(original, got) || !bytes.Equal(*env.AccessContext.Assignment, *original.Envelope.AccessContext.Assignment) {
					t.Fatal("changed input or assignment")
				}
				stored, _ := json.Marshal(env)
				if tc == "restart" {
					checkSessionRefusalWire(t, e, got, *r)
				}
				if bytes.Contains(stored, []byte("session_refusal")) {
					t.Fatal("one-shot reference persisted in input metadata")
				}
				for range 2 {
					if err := poll(); err != nil {
						t.Fatal(err)
					}
				}
				if len(a.attempts) != 3 || len(a.submitted) != 2 {
					t.Fatal("sent again after acceptance")
				}
			case "queued", "other message":
				if err != nil || len(a.attempts) != 2 || mm.calls != before+1 || mm.posts[len(mm.posts)-1].Message != "The pending protected request lost its session. Send a new mention." {
					t.Fatal("missing notice", err)
				}
				e = &Engine{Config: e.Config, MM: mm, API: a, Bot: e.Bot, SourceID: e.SourceID}
				if err := poll(); err != nil || len(a.submitted) != 2 || a.submitted[1].Envelope.Anchor != strings.Repeat("t", 26) || a.submitted[1].Envelope.SessionRefusal != nil || !strings.Contains(joinedInput(a.submitted[1].Messages), "next question") {
					t.Fatalf("independent question lost: %v, accepted=%d", err, len(a.submitted))
				}
			case "lost redemption":
				if err == nil || err.Error() != "no receipt" {
					t.Fatal("replacement result should be unknown", err)
				}
				checkNotice("Не удалось подтвердить приём вопроса. Автоматически повторять его не буду.", 3)
			case "conflict":
				if err == nil || err.Error() != "Orpheus HTTP 409: session_refusal_conflict" {
					t.Fatal("replacement was not refused", err)
				}
				checkNotice("Среда недоступна. Пришлите вопрос и файлы новым сообщением.", 3)
			case "author", "readers", "membership unavailable", "directory denied":
				// An unmentioned post by another author is not eligible. Missing
				// directory or roster evidence must fail before dispatch.
				want := map[string]string{
					"readers":                "directory could not resolve current recipients",
					"membership unavailable": "audience unavailable",
					"directory denied":       "account directory did not confirm this audience",
				}[tc]
				if (err == nil) != (want == "") || err != nil && err.Error() != want || mm.calls != before || len(a.attempts) != 2 || len(a.submitted) != 1 {
					t.Fatal("incorrect outcome without confirmed access", err)
				}
				// Restore the exact input and verify the question was not discarded.
				mm.posts[idx].UserID = mm.audience[1]
				mm.audience = mm.audience[:2]
				mm.fail = false
				accountDirectoryHTTP = directory
				if err := poll(); err != nil || len(a.attempts) != 3 || len(a.submitted) != 2 ||
					a.submitted[1].Envelope.SessionRefusal == nil || a.submitted[1].Envelope.SessionRefusal.RequestKey != receipt.RequestKey {
					t.Fatal("lost input after access was confirmed", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				checkNotice("The pending protected request lost its session. Send a new mention.", 2)
			}
		})
	}
}

// Exercise the generated response and request formats without a listener.
func checkSessionRefusalWire(t *testing.T, e *Engine, p pending, refusal api.SessionRefusal) {
	t.Helper()
	client, err := orpheus.New(e.Config, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	env := p.Envelope
	key := env.Key()
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	calls := 0
	http.DefaultTransport = localRoundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		var reply any
		switch req.Method {
		case http.MethodGet:
			reply = api.SessionPage{Items: []api.Session{{ID: env.SessionRefusal.SessionID, Namespace: new(key.Namespace()), ExternalKey: new(key.External()), SessionRefusals: &[]api.SessionRefusal{refusal}}}}
		case http.MethodPost:
			raw, err := io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return nil, err
			}
			var body api.CreateSession
			op := uuid.MustParse(key.Operation(env.Anchor, "session", key.External(), p.Predecessor))
			if json.Unmarshal(raw, &body) != nil || body.SessionRefusal == nil || *body.SessionRefusal != *env.SessionRefusal ||
				body.AccessContext == nil || body.AccessContext.Assignment == nil || !bytes.Equal(*body.AccessContext.Assignment, *env.AccessContext.Assignment) ||
				req.Header.Get("Idempotency-Key") != op.String() ||
				!agentcontract.VerifyAssignmentRequest(os.Getenv("ORPHEUS_AUDIENCE_SECRET"), req.URL.Path, op, sha256.Sum256(raw), req.Header.Get(agentcontract.AssignmentRequestHeader)) {
				t.Error("replacement session lost the receipt, original signature or stable request key")
			}
			reply = api.Accepted{SessionID: uuid.New(), RunID: uuid.New(), MessageID: uuid.New()}
		default:
			return nil, errors.New("unexpected request")
		}
		raw, err := json.Marshal(reply)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(raw))}, err
	})
	sessions, err := client.Sessions(t.Context(), key.Namespace(), key.External())
	if err != nil || len(sessions) != 1 || sessions[0].SessionRefusals == nil || !reflect.DeepEqual(*sessions[0].SessionRefusals, []api.SessionRefusal{refusal}) {
		t.Fatal("lost refusal in session page", err)
	}
	_, err = client.Submit(t.Context(), p.Workflow, env, p.Messages, "", "", p.Predecessor)
	if err != nil || calls != 2 {
		t.Fatal("missing replacement session request", err)
	}
	if _, err = client.Submit(t.Context(), p.Workflow, env, p.Messages, env.SessionRefusal.SessionID.String(), "", p.Predecessor); err == nil || calls != 2 {
		t.Fatal("refusal used to resume a prior session")
	}
}
