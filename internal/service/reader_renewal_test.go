package service

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
)

// The virtual clock advances the lifetime of the *same* completed assignment.
// There is no new observation time, signature, submission or model run.
func TestReaderRenewal(t *testing.T) {
	for _, minute := range []int{48, 53} {
		for _, scenario := range []string{"1199", "1201", "no_release", "no_scope", "wrong_key", "changed_author", "changed_message", "changed_source", "changed_scope", "revoked", "lost_ack", "replaced_route"} {
			t.Run(fmt.Sprintf("13%02d/%s", minute, scenario), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					e, c, m, k, w := replyFixture(t, minute)
					var logs bytes.Buffer
					e.logger = slog.New(slog.NewJSONHandler(&logs, nil))
					if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil {
						t.Fatal(err)
					}
					s := &c.snapshot.Sessions[0]
					stored := bytes.Clone(s.Messages[0].Metadata)
					_, a, err := readerInput(k, *s)
					if err != nil {
						t.Fatal(err)
					}
					seconds := 1201
					if scenario == "1199" {
						seconds = 1199
					}
					time.Sleep(time.Duration(seconds) * time.Second)
					e = restartReader(e)
					_ = e.Thread(t.Context(), w, k, m.channel, true)
					if m.calls != 0 || c.claims != 0 || c.receipts != 0 {
						t.Fatal("expired review allowed delivery")
					}
					renew := func() {
						if minute == 48 {
							c.sign("question_only", k.Channel)
						} else {
							c.sign("author_sources", m.dm.ID)
						}
					}
					if scenario != "no_scope" {
						renew()
					}
					if seconds > 1200 {
						if a.Verify(os.Getenv("ORPHEUS_AUDIENCE_SECRET"), time.Now()) == nil || e.confirmExternal(t.Context(), a) == nil {
							t.Fatal("old assignment valid for new admission")
						}
					}
					switch scenario {
					case "no_release":
						c.refuseClaim = true
					case "wrong_key":
						t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("y", 32))
					case "changed_author":
						m.posts[1].UserID = strings.Repeat("n", 26)
					case "changed_message":
						m.posts[1].Message += " edited"
					case "changed_source":
						m.channel.TeamID = strings.Repeat("f", 26)
					case "changed_scope":
						w.EffectiveRevision += "changed"
					case "revoked":
						c.denied = true
					case "lost_ack":
						m.loseReply = true
					case "replaced_route":
						if minute == 48 {
							c.sign("author_sources", m.dm.ID)
						} else {
							c.sign("question_only", k.Channel)
						}
					}
					for range 4 {
						e = restartReader(e)
						_ = e.Thread(t.Context(), w, k, m.channel, true)
					}
					want := 0
					if scenario == "1199" || scenario == "1201" || scenario == "lost_ack" {
						want = 1
					}
					if len(c.attempts) != 1 || len(c.submitted) != 1 || m.calls != want || c.claims != want || c.receipts != want || !bytes.Equal(stored, s.Messages[0].Metadata) ||
						strings.Count(logs.String(), "\"result\":\"sent\"") != want || strings.Count(logs.String(), "\"result\":\"verified\"") != want {
						t.Fatalf("seconds=%d attempts=%d submissions=%d claims=%d sends=%d receipts=%d", seconds, len(c.attempts), len(c.submitted), c.claims, m.calls, c.receipts)
					}
					if scenario == "no_release" || scenario == "revoked" || scenario == "no_scope" {
						c.refuseClaim = false
						c.denied = false
						renew()
						for range 2 {
							_ = restartReader(e).Thread(t.Context(), w, k, m.channel, true)
						}
						if len(c.submitted) != 1 || m.calls != 1 || c.receipts != 1 {
							t.Fatal("confirmed recovery did not release once")
						}
					}
					if !bytes.Equal(stored, s.Messages[0].Metadata) || !conversation.HasMetadata(stored) {
						t.Fatal("changed original")
					}
					t.Logf("elapsed=%ds, starts=%d, claims=%d, replies=%d, receipts=%d", seconds, len(c.submitted), c.claims, m.calls, c.receipts)
				})
			})
		}
	}
}
