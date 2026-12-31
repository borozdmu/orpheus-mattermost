package service

import (
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
)

func TestMarkWaitingReceipt(t *testing.T) {
	for _, phase := range []string{"lost", "unknown", "limited"} {
		t.Run(phase, func(t *testing.T) {
			e, c, m, p, _ := currentReaders(t, "mark", "")
			e.Bot.Username = "mark"
			m.channel.Type = "D"
			m.audience = []string{e.Bot.ID, p.Actor}
			e.Config.Workflows[0].DirectMessages = true
			e.Config.AccessNoticesFrom = time.UnixMilli(1)
			w, err := e.Config.Route(p.Chat, "D")
			if err != nil || w == nil {
				t.Fatal(err)
			}
			key := conversation.Key{Source: e.SourceID, Workflow: w.ID, Channel: p.Chat, Root: p.RootID}
			e.API = recovery38Core{c}
			sink := &stagedRefusalSource{localSource: localSource{m}, phase: phase}
			e.MM = sink
			m.posts[0].Message = "@mark На лендинге за понедельник 900 переходов и 45 заявок. Сколько это в процентах?"
			var outage error = &orpheus.Error{Status: 503, Code: "service_credentials_unavailable"}
			poll := func() error {
				c.failure = outage
				e = restartReader(e)
				return e.Thread(t.Context(), *w, key, m.channel, true)
			}
			if poll() == nil || sink.attempts != 1 || len(m.posts) != 1 {
				t.Fatal("expected first attempt")
			}
			sink.phase = ""
			if poll() == nil || len(c.submitted) != 0 {
				t.Fatal("unexpected admission")
			}
			if phase == "lost" {
				m.posts = append(m.posts, *sink.hidden)
			}
			if poll() == nil {
				t.Fatal("expected service still unavailable")
			}
			wantAttempts, wantNotices := 1, 1
			if phase == "unknown" {
				wantNotices = 0
			}
			if phase == "limited" {
				wantAttempts = 2
			}
			t.Logf("attempts=%d notices=%d", sink.attempts, len(m.posts)-1)
			if sink.attempts != wantAttempts || len(m.posts)-1 != wantNotices {
				t.Error("temporary notice retried without proof")
			}
			for _, msg := range m.posts[1:] {
				if msg.ChannelID != key.Channel || msg.RootID != key.Root || msg.Message != "Временный сбой. Повторять вопрос пока не нужно." {
					t.Fatal("unsafe notice")
				}
			}
			outage = nil
			if err := poll(); err != nil || len(c.submitted) != 1 || !strings.Contains(joinedInput(c.submitted[0].Messages), "900 переходов") {
				t.Fatal("waiting notice suppressed the question", err)
			}
		})
	}
}
