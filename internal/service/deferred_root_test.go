package service

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus/agentcontract"
)

func TestDeferredRootWaitsForExplicitThreadRequest(t *testing.T) {
	for _, mode := range []string{"resume", "other author", "unbound", "changed text", "structured content", "edited", "deleted", "wrong channel", "file added", "bot post", "missing card", "unknown locality"} {
		t.Run(mode, func(t *testing.T) {
			e, a, mm, _, key, w := protectedFixture(t)
			root := mm.posts[0]
			corporateDirectory(t)
			e.SourceID = w.Mattermost.Source(e.Bot.ID)
			key.Source = e.SourceID
			w.AgentID = "finance"
			w.Access.VerifyAccountCards = true
			w.Access.ScopeContext = map[string]any{"agent_id": "finance", "policy_space_id": "finance-test"}
			w.Access.IdentityProjection.ActorField = "actor_user_id"
			w.Access.IdentityProjection.AudienceField = "reader_user_ids"

			w.ParticipantRouting = true
			w.PrivateChannels = true
			w.Since = time.UnixMilli(root.CreateAt + 1)
			w.AdmitFrom = time.UnixMilli(3000).UTC()
			w.MessageBatchWindow = 0
			w.StartOnMention = new(true)
			w.DeferredRoots = []string{fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%s:%s:%d:%s", mm.bot, key.Channel, key.Root, root.UserID, root.CreateAt, root.Message))))}
			for range 2 {
				if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
					t.Fatal(err)
				}
				if len(a.attempts) != 0 || mm.reads != 0 || len(mm.posts) != 1 {
					t.Fatal("old root triggered activity")
				}
			}
			appendAccessPost(mm, key, strings.Repeat("x", 26), root.UserID, "ordinary comment", 2500)
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
				t.Fatal(err)
			}
			if len(a.attempts) != 0 || len(mm.posts) != 2 {
				t.Fatal("casual reply released root")
			}
			author := root.UserID
			switch mode {
			case "other author", "missing card":
				author = strings.Repeat("n", 26)
				mm.audience = append(mm.audience, author)
				if mode == "missing card" {
					mm.audience = []string{mm.bot, author}
				}
			case "unbound":
				w.DeferredRoots = []string{strings.Repeat("0", 64)}
			case "changed text":
				mm.posts[0].Message += " changed"
			case "structured content":
				mm.posts[0].Props = map[string]json.RawMessage{"attachments": json.RawMessage(`[{}]`)}
			case "edited":
				mm.posts[0].EditAt = 2000
			case "deleted":
				mm.posts[0].DeleteAt = 2000
			case "wrong channel":
				mm.posts[0].ChannelID = strings.Repeat("w", 26)
			case "file added":
				mm.posts[0].FileIDs = []string{strings.Repeat("f", 26)}
			case "bot post":
				mm.posts[0].UserID = mm.bot
			case "unknown locality":
				mm.channel.Shared = ""
			}
			fresh := strings.Repeat("z", 26)
			e.Config.Workflows[0] = w
			appendAccessPost(mm, key, fresh, author, "@orpheus please continue", 3000)
			err := e.Thread(t.Context(), w, key, mm.channel, true)
			if mode == "missing card" || mode == "unknown locality" {
				if err == nil || len(a.attempts) > 0 {
					t.Fatal("unconfirmed audience admitted")
				}
				return
			}
			if err != nil || len(a.attempts) != 1 {
				t.Fatal(err, len(a.attempts))
			}
			attempt := a.attempts[0]
			env := attempt.Envelope
			if env.Anchor != fresh || !slices.Equal(env.TriggerIDs, []string{fresh}) || env.AccessContext.Subject.ID != author || len(env.Request.Files) > 0 {
				t.Fatal("wrong trigger, principal or attachment")
			}
			want := mode == "resume" || mode == "other author"
			if slices.Contains(env.ContextIDs, root.ID) != want || strings.Contains(attempt.Messages[0].Text, "ORIGINAL_REQUEST_BODY") != want {
				t.Fatal("wrong retained context", env.ContextIDs)
			}
			if env.AccessContext.Assignment == nil {
				t.Fatal("missing assignment")
			}
			task, err := agentcontract.Decode(*env.AccessContext.Assignment)
			if err != nil || task.Author.ID != author || task.Agent != "finance" || task.Delivery.Message != fresh ||
				strings.Contains(task.Text, "ORIGINAL_REQUEST_BODY") != want || task.Verify(strings.Repeat("a", 32), task.Confirmation.ObservedAt) != nil {
				t.Fatal("bad signed assignment", err)
			}
			completeAccessRun(a)
			e.pending = nil
			if err = e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(a.attempts) != 1 {
				t.Fatal("duplicate after recovery", err)
			}

		})
	}
}

func TestTypeCutoverRetainsDeferredSourceAndRejectsLegacyInvocations(t *testing.T) {
	for _, kind := range []string{"D", "G", "P", "O"} {
		t.Run(kind, func(t *testing.T) {
			e, a, mm, _, key, w := protectedFixture(t)
			w.StartOnMention = new(true)
			w.ParticipantRouting = true
			w.DirectMessages, w.PrivateChannels, w.GroupMessages, w.PublicTeamAudience = true, true, true, true
			w.AdmitFrom = time.UnixMilli(3000).UTC()
			mm.channel.Type = kind
			root := mm.posts[0]
			root.Message = "@orpheus earlier"
			mm.posts[0] = root
			appendAccessPost(mm, key, strings.Repeat("x", 26), root.UserID, "@orpheus /model", 2999)
			if candidate(mm.posts[1], mm.channel, w, e.Bot, time.Time{}) {
				t.Fatal("old model command selected")
			}
			fresh := root
			fresh.CreateAt = 3000
			if !candidate(fresh, mm.channel, w, e.Bot, time.Time{}) {
				t.Fatal("input received during restart was skipped")
			}
			if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil || len(mm.posts) != 2 || len(a.attempts) > 0 {
				t.Fatal("old post or command dispatched", err)
			}
		})
	}
}
