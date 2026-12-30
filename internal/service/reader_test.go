package service

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

// External Core boundary only. The receiver checks the reviewer's signature
// and actual recipient through its normal path, including after a restart.
type readerCore struct {
	ordinary    bool
	probes      []string
	breakProof  bool
	refuseClaim bool
	path        string
	sign        func(scope, destination string)
	*accessAPI
	mode, dm, answer          string
	denied                    bool
	onClaim                   func()
	choices, claims, receipts int
}

func (c *readerCore) Submit(ctx context.Context, w config.Workflow, env conversation.Envelope, input []conversation.InputMessage, sid, rid, pre string) (conversation.Accepted, error) {
	if c.ordinary && !env.SingleReply {
		return c.accessAPI.Submit(ctx, w, env, input, sid, rid, pre)
	}
	c.choices++
	if !env.SingleReply || len(input) != 1 || sid != "" || rid != "" || pre != "" || env.Report != nil || len(env.Request.Files) > 0 || env.AccessProof != nil {
		return conversation.Accepted{}, errors.New("group session inherited")
	}
	a, err := agentcontract.Decode(*env.AccessContext.Assignment)
	if err != nil || a.Verify(os.Getenv("ORPHEUS_AUDIENCE_SECRET"), time.Now()) != nil || input[0].Text != a.Text || strings.Contains(input[0].Text, "PRIOR_CONTEXT_PRIVATE") {
		return conversation.Accepted{}, errors.New("wrong question")
	}
	res, err := c.accessAPI.Submit(ctx, w, env, input, sid, rid, pre)
	s := &c.snapshot.Sessions[len(c.snapshot.Sessions)-1]
	s.ExternalKey = env.Key().External()
	s.AllowMultipleRuns = false
	if c.mode == "author_dm" {
		s.Services = []string{"kord"}
	}
	r := &s.Runs[0]
	r.CreatedAt = time.Now()
	r.Hooks = nil
	r.Status = "completed"
	r.FinalMessageID = uuid.NewString()
	s.Messages = append(s.Messages, conversation.Message{ID: r.FinalMessageID, RunID: r.ID, Kind: "answer", Role: "assistant", Text: c.answer})
	return res, err
}
func (c *readerCore) RecordDelivery(ctx context.Context, sid, rid string, id uuid.UUID, b api.DeliveryUpdate) (api.DeliveryDecision, error) {
	if c.ordinary && len(c.snapshot.Sessions) == 2 && sid == c.snapshot.Sessions[1].ID && rid == c.snapshot.Sessions[1].Runs[0].ID {
		d, err := c.fakeAPI.RecordDelivery(ctx, sid, rid, id, b)
		c.snapshot.Sessions[1].Runs[0].Deliveries = []api.DeliveryAttempt{d.Attempt}
		return d, err
	}
	if b.Action == "claim" && c.refuseClaim {
		return api.DeliveryDecision{}, errReplyUnconfirmed
	}
	if (b.Action == "claim") != (b.TextSHA256 != nil) || b.TextSHA256 != nil && *b.TextSHA256 != attachments.Hash([]byte(c.answer)) {
		return api.DeliveryDecision{}, errReplyUnconfirmed
	}
	d, err := c.fakeAPI.RecordDelivery(ctx, sid, rid, id, b)
	if b.Action == "claim" {
		c.claims++
		if c.onClaim != nil {
			c.onClaim()
		}
	}
	if b.Action == "receipt_verified" {
		c.receipts++
	}
	c.snapshot.Sessions[0].Runs[0].Deliveries = []api.DeliveryAttempt{d.Attempt}
	return d, err
}
func replyFixture(t *testing.T, minute int) (*Engine, *readerCore, *readerMM, conversation.Key, config.Workflow) {
	t.Helper()
	e, a, m, k, w := currentReader(t, minute)
	return e, signedReader(t, minute, e, a, m, k, w), m, k, w
}

func signedReader(t *testing.T, minute int, e *Engine, a *accessAPI, m *readerMM, k conversation.Key, w config.Workflow) *readerCore {
	t.Helper()
	c := &readerCore{accessAPI: a, mode: "public_text", answer: "Notice periods vary by contract and local rules."}
	if minute == 53 {
		c.mode = "author_dm"
		c.dm = m.dm.ID
		c.answer = "Your synthetic contract has a ten-day notice period."
	}
	e.API = c
	installRouteDirectory(t, c)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("ORPHEUS_MM_REPLY_EVIDENCE", dir)
	t.Setenv("ORPHEUS_MM_REPLY_REVIEW_PUBLIC_KEY", base64.StdEncoding.EncodeToString(pub))
	e.Replies = loadReplyAuthority()
	q, err := e.readerQuestion(t.Context(), w, k, m.posts[len(m.posts)-1])
	if err != nil {
		t.Fatal(err)
	}
	c.path = filepath.Join(dir, k.Invocation(q.Post.ID).String()+".route.json")
	c.sign = func(scope, dest string) {
		now := time.Now().Unix()
		seal := routeSeal{Scope: scope, Destination: dest, Issued: now, Until: now + 600}
		seal.Signature = ed25519.Sign(priv, seal.statement(q))
		data, _ := json.Marshal(seal)
		if err := os.WriteFile(c.path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if minute == 48 {
		c.sign("question_only", k.Channel)
	} else {
		c.sign("author_sources", m.dm.ID)
	}
	return c
}
func restartReader(e *Engine) *Engine {
	return &Engine{logger: e.logger, API: e.API, MM: e.MM, Config: e.Config, Bot: e.Bot, SourceID: e.SourceID, Replies: e.Replies, Sandbox: e.Sandbox}
}
func TestReaderQuestions(t *testing.T) {
	for _, minute := range []int{48, 53} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("13%02d/lost=%t", minute, lost), func(t *testing.T) {
				e, c, m, k, w := replyFixture(t, minute)
				var logs bytes.Buffer
				e.logger = slog.New(slog.NewJSONHandler(&logs, nil))
				c.lost = lost
				m.loseReply = lost
				err := e.Thread(t.Context(), w, k, m.channel, true)
				if len(c.submitted) != 1 || !lost && err != nil {
					t.Fatalf("admission count=%d, choices=%d, err=%v", len(c.submitted), c.choices, err)
				}
				env, a, err := readerInput(k, c.snapshot.Sessions[0])
				if err != nil || a.Audience.Complete != (minute == 53) || a.InvocationID != k.Invocation(m.posts[1].ID) || env.Anchor != m.posts[1].ID {
					t.Fatalf("wrong binding %v", err)
				}
				for range 4 {
					e = restartReader(e)
					err = e.Thread(t.Context(), w, k, m.channel, true)
				}
				if err != nil || len(c.attempts) != 1 || c.choices != 1 || c.claims != 1 || c.receipts != 1 || m.calls != 1 {
					t.Fatalf("admissions=%d choices=%d claims=%d receipts=%d sends=%d err=%v", len(c.attempts), c.choices, c.claims, c.receipts, m.calls, err)
				}
				if minute == 48 {
					if len(m.private) != 0 || len(m.posts) != 3 || m.posts[2].RootID != k.Root || m.posts[2].Message != c.answer {
						t.Fatal("wrong public target")
					}
				} else if len(m.posts) != 2 || len(m.private) != 1 || m.private[0].Message != c.answer || m.private[0].RootID != "" {
					t.Fatal("wrong direct target")
				}
				started, routed, sent := 0, 0, 0
				for line := range strings.SplitSeq(logs.String(), "\n") {
					var event map[string]any
					if json.Unmarshal([]byte(line), &event) != nil || event["msg"] != "message_trace" {
						continue
					}
					if strings.Contains(line, m.dm.ID) || strings.Contains(line, c.answer) || strings.Contains(line, a.Author.ID) || strings.Contains(line, a.Text) {
						t.Fatal("trace disclosed private fields")
					}
					switch {
					case event["stage"] == "run" && event["result"] == "started" && event["reason"] == "core_accepted":
						started++
					case event["stage"] == "delivery" && event["result"] == "verified" && event["reason"] == c.mode+"_verified":
						routed++
					case event["stage"] == "delivery" && event["result"] == "sent" && event["reason"] == "answer":
						sent++
					default:
						continue
					}
					if event["chat_id"] != k.Channel || event["root_id"] != k.Root || event["message_id"] != env.Anchor || event["run_id"] != c.snapshot.Sessions[0].Runs[0].ID ||
						event["stage"] != "run" && event["reply_id"] != *c.snapshot.Sessions[0].Runs[0].Deliveries[0].ReplyID {
						t.Fatal("trace mismatch")
					}
				}
				if started != 1 || routed != 1 || sent != 1 {
					t.Fatalf("started=%d verified=%d sent=%d", started, routed, sent)
				}
				t.Logf("one admission, one reply, one receipt. verified_private=%t", minute == 53)
			})
		}
	}
}

func TestReaderRejectsUnprovenRelease(t *testing.T) {
	for _, minute := range []int{48, 53} {
		scenarios := []string{"revoked", "actor_left", "edited", "wrong_key", "source_changed", "wrong_route_proof", "no_isolation", "not_same_output", "cancelled", "target_changed", "post_claim_revoked", "wrong_session", "expired", "lost_receipt", "no_authority"}
		if minute == 48 {
			scenarios = append(scenarios, "no_public_approval", "group_tools", "other_input")
		} else {
			scenarios = append(scenarios, "third_reader", "other_dm", "not_direct", "author_deleted")
		}
		for _, scenario := range scenarios {
			t.Run(fmt.Sprintf("13%02d/%s", minute, scenario), func(t *testing.T) {
				e, c, m, k, w := replyFixture(t, minute)
				var logs bytes.Buffer
				e.logger = slog.New(slog.NewJSONHandler(&logs, nil))
				if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil {
					t.Fatal(err)
				}
				s := &c.snapshot.Sessions[0]
				_, task, err := readerInput(k, *s)
				if err != nil {
					t.Fatal(err)
				}
				if err = e.confirmExternal(t.Context(), task); err != nil {
					t.Fatalf("recheck failed: %v", err)
				}
				switch scenario {
				case "revoked":
					c.denied = true
				case "actor_left":
					m.audience = []string{m.bot, strings.Repeat("n", 26)}
				case "edited":
					m.posts[1].Message += " changed"
				case "wrong_key":
					t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("b", 32))
				case "source_changed":
					m.channel.TeamID = strings.Repeat("y", 26)
				case "wrong_route_proof":
					c.breakProof = true
				case "no_isolation":
					c.refuseClaim = true
				case "not_same_output":
					s.Messages[1].Text = "different"
				case "cancelled":
					s.Runs[0].CancelRequested = true
				case "target_changed":
					c.sign("author_sources", m.dm.ID)
					if minute == 53 {
						c.sign("question_only", k.Channel)
					}
				case "post_claim_revoked":
					c.onClaim = func() { c.denied = true }
				case "wrong_session":
					s.ExternalKey = "elsewhere"
				case "expired":
					env, _, err := readerInput(k, *s)
					if err != nil {
						t.Fatal(err)
					}
					task.Confirmation.ObservedAt = time.Now().Add(-time.Hour)
					if err = task.Seal(os.Getenv("ORPHEUS_AUDIENCE_SECRET")); err != nil {
						t.Fatal(err)
					}
					raw, _ := json.Marshal(task)
					env.AccessContext.Assignment = new(json.RawMessage(raw))
					env.AccessContext.ContextObservedAt = task.Confirmation.ObservedAt
					s.Messages[0].Metadata = testMetadata(env)
				case "lost_receipt":
					m.loseReply = true
				case "no_authority":
					e.Replies = nil
				case "no_public_approval":
					c.refuseClaim = true
				case "group_tools":
					s.Services = []string{"kord"}
				case "other_input":
					c.sign("ambiguous", k.Channel)
				case "third_reader":
					m.members = append(m.members, strings.Repeat("n", 26))
				case "other_dm":
					m.members = []string{m.bot, strings.Repeat("n", 26)}
				case "not_direct":
					m.dm.Type = "G"
				case "author_deleted":
					m.users[task.Author.ID] = mattermost.User{ID: task.Author.ID, DeleteAt: 1}
				}
				for i := range 3 {
					e = restartReader(e)
					_ = e.Thread(t.Context(), w, k, m.channel, true)
					if scenario == "lost_receipt" && i == 0 {
						if m.calls != 1 {
							t.Fatal("missing initial write")
						}
						m.posts = m.posts[:2]
						m.private = nil // cannot confirm the write by reading history
					}
				}
				if m.calls != 0 && scenario != "lost_receipt" || m.calls > 1 || c.receipts != 0 || c.choices != 1 || len(c.attempts) != 1 ||
					strings.Contains(logs.String(), "\"result\":\"sent\"") || strings.Contains(logs.String(), "_verified\"") {
					t.Fatalf("attempts=%d sends=%d receipts=%d", len(c.attempts), m.calls, c.receipts)
				}
			})
		}
	}
}

func TestReaderAdmissionAndRecovery(t *testing.T) {
	for _, minute := range []int{48, 53} {
		for _, scenario := range []string{"absent", "wrong_key", "bad_proof", "no_authority", "no_route", "replaced_bot", "admission_revoked", "restore", "changed_roster", "repaired_profile"} {
			t.Run(fmt.Sprintf("13%02d/%s", minute, scenario), func(t *testing.T) {
				e, c, m, k, w := replyFixture(t, minute)
				switch scenario {
				case "absent":
					m.audience = []string{m.bot, strings.Repeat("n", 26)}
				case "wrong_key":
					t.Setenv("ORPHEUS_AUDIENCE_SECRET", "")
				case "bad_proof":
					c.breakProof = true
				case "no_authority":
					e.Replies = nil
				case "admission_revoked":
					c.denied = true
				case "no_route":
					c.sign("", k.Channel)
				case "replaced_bot":
					e.Bot.ID = strings.Repeat("z", 26)
				case "changed_roster", "repaired_profile", "restore":
					if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil {
						t.Fatal(err)
					}
					switch scenario {
					case "changed_roster":
						m.audience = append(m.audience, strings.Repeat("f", 26))
					case "repaired_profile":
						m.users = nil
					case "restore":
						c.denied = true
						_ = restartReader(e).Thread(t.Context(), w, k, m.channel, true)
						if m.calls != 0 {
							t.Fatal("sent after revocation")
						}
						c.denied = false
					}
					for range 3 {
						_ = restartReader(e).Thread(t.Context(), w, k, m.channel, true)
					}
					if c.choices != 1 || len(c.attempts) != 1 || m.calls != 1 || c.receipts != 1 {
						t.Fatalf("attempts=%d sends=%d receipts=%d", len(c.attempts), m.calls, c.receipts)
					}
					return
				}
				_ = e.Thread(t.Context(), w, k, m.channel, true)
				if len(c.attempts) != 0 || m.calls != 0 {
					t.Fatal("unconfirmed input accepted")
				}
			})
		}
	}
}
