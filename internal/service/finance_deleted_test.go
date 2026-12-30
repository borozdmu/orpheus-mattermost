package service

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

// Exercise Finance's signed per-participant assignment, including deletion
// before admission and removal of a reply whose parent remains available.
func TestFinanceDeletedAfterAccept(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		status                  int
		completed, preAdmission bool
		cancelled, posted       int
		permanent               bool
	}{
		{"active-root-404", 404, false, false, 1, 0, true},
		{"completed-root-404", 404, true, false, 0, 0, true},
		{"active-root-403", 403, false, false, 1, 0, false},
		{"control-before-acceptance-404", 404, false, true, 0, 0, true},
		{"control-no-deletion-completed", 0, true, false, 0, 1, false},
		{"deleted-reply-live-root", 0, true, false, 0, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, a, mm, _, k, w := protectedFixture(t)
			skillDirectory(t)
			w.Services = []string{"kord"}
			w.AgentID = "finance"
			w.ParticipantRouting = true
			w.RetryThreadAccess = true
			w.Mattermost.BaseURL = "https://synthetic.invalid"
			e.SourceID = w.Mattermost.Source(e.Bot.ID)
			k.Source = e.SourceID
			w.Access.VerifyAccountCards = true
			w.Access.ScopeContext = map[string]any{"agent_id": w.AgentID, "policy_space_id": "participants"}
			w.Access.IdentityProjection.ActorField = "actor_user_id"
			w.Access.IdentityProjection.AudienceField = "reader_user_ids"
			delete(w.Access.IdentityProjection.Subjects, strings.Repeat("n", 26))
			w.StartOnMention = new(true)

			w.PrivateChannels = true
			e.Config.Workflows[0] = w
			m := &deletedThread{accessSource: mm}
			e.MM = m
			e.API = deletionAPI{accessAPI: a}
			buf := captureTrace(t, e)
			rt := Runtime{Engine: e, Logger: slog.New(slog.DiscardHandler), cfg: e.Config,
				channels: map[string]mattermost.Channel{k.Channel: mm.channel}, jobs: map[conversation.Key]*scheduled{},
				active: map[conversation.Key]int{}, watchers: map[string]context.CancelFunc{}, watchKeys: map[string]conversation.Key{}}
			var wg sync.WaitGroup
			ctx, stop := context.WithCancel(t.Context())
			defer func() { stop(); wg.Wait() }()
			dispatch := func() {
				t.Helper()
				j := rt.jobs[k]
				if j == nil {
					t.Fatal("not scheduled")
				}
				j.Dirty = false
				j.Working = true
				rt.running++
				rt.work(ctx, ctx, &wg, k, w, mm.channel, true)
			}
			child := tc.name == "deleted-reply-live-root"
			if child {
				mm.posts[0].Message = "synthetic parent"
				appendAccessPost(mm, k, strings.Repeat("q", 26), mm.posts[0].UserID, "@orpheus synthetic reply", 1400)
			}
			original := mm.posts[len(mm.posts)-1]
			rt.event(mattermost.Event{Post: original})
			if !tc.preAdmission {
				dispatch()
				if len(a.attempts) != 1 || len(a.submitted) != 1 {
					t.Fatal("wrong number accepted")
				}
				buf.one(t, original.ID, "run", "started", "core_accepted")
				if a.attempts[0].Envelope.AccessContext == nil || a.attempts[0].Envelope.AccessContext.Assignment == nil {
					t.Fatal("no protected assignment")
				}
				a.snapshot.Sessions[0].ExternalKey = k.External()
				if tc.completed {
					s := &a.snapshot.Sessions[0]
					r := &s.Runs[0]
					r.Status = "completed"
					r.FinalMessageID = uuid.NewString()
					s.Messages = append(s.Messages, conversation.Message{ID: r.FinalMessageID, RunID: r.ID, Role: "assistant", Kind: "answer", Text: "synthetic", Position: len(s.Messages)})
				}
			}
			if tc.status != 0 || child {
				if child {
					mm.posts = mm.posts[:1]
				}
				m.status = tc.status
				original.DeleteAt = 2000
				rt.event(mattermost.Event{Post: original, Deleted: true})
				buf.one(t, original.ID, "received", "seen", "deleted")
			} else {
				rt.hint(k)
			}
			if j := rt.jobs[k]; j == nil {
				t.Fatal("follow-up missing")
			}
			dispatch()
			suspended := rt.jobs[k] != nil && rt.jobs[k].Retry.Permanent
			nr, _ := buf.count(t, original.ID, "route", "failed", "thread_not_found")
			ns, _ := buf.count(t, original.ID, "queue", "failed", "thread_suspended")
			na, _ := buf.count(t, original.ID, "delivery", "sent", "answer")
			q, _ := buf.count(t, original.ID, "queue", "waiting", "queued")
			if (tc.status != 0 || child) && q != 2 {
				t.Fatal("missing queued marker")
			}
			if a.cancelled != tc.cancelled || mm.calls != tc.posted || na != tc.posted || suspended != tc.permanent {
				t.Fatal("wrong result")
			}
			nc, _ := buf.count(t, original.ID, "run", "waiting", "cancel_requested")
			if nc != tc.cancelled {
				t.Fatal("cancellation mismatch")
			}
			nd, _ := buf.count(t, original.ID, "route", "failed", "thread_read_denied")
			if nd > 1 || (nd == 1) != (tc.status == 403) {
				t.Fatal("wrong denial trace")
			}
			if tc.preAdmission {
				if nr != 1 || ns != 1 || len(a.attempts) != 0 {
					t.Fatal("missing pre-admission failure")
				}
			} else if len(a.attempts) != 1 || nr > 1 || ns > 1 || (nr == 1) != (tc.status == 404) || (ns == 1) != tc.permanent {
				t.Fatal("post-acceptance trace or submission changed")
			}
		})
	}
}
