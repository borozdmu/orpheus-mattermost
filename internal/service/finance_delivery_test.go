package service

import (
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
)

// The roster is unchanged. Only a reader's permission to use Finance changes.
func TestFinanceRevocationAfterCalculation(t *testing.T) {
	e, core, mm, p, directory := currentReaders(t, "finance", "")
	e.Bot.Username = "finance"
	e.API = recovery38Core{core}
	w, err := e.Config.Route(p.Chat, mm.channel.Type)
	if err != nil || w == nil {
		t.Fatal("missing Finance route", err)
	}
	w.MessageBatchWindow = 0
	key := conversation.Key{Source: e.SourceID, Workflow: w.ID, Channel: p.Chat, Root: p.RootID}
	reader := strings.Repeat("n", 26)
	mm.audience = []string{mm.bot, p.Actor, reader}
	mm.posts[0].Message = "@finance Сравни чистый поток двух компаний за ноябрь."
	mm.posts[0].CreateAt = time.Now().Add(-time.Minute).UnixMilli()
	poll := func() {
		t.Helper()
		e = restartReader(e)
		if err := e.Thread(t.Context(), *w, key, mm.channel, true); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(text string) {
		t.Helper()
		finishOrdinary(core, key)
		s := &core.snapshot.Sessions[len(core.snapshot.Sessions)-1]
		s.Messages[len(s.Messages)-1].Text = text
	}
	poll()
	if len(core.submitted) != 1 {
		t.Fatal("missing original request")
	}
	finish("Закрытый расчёт за ноябрь")
	directory.blocked = reader
	directory.checked = nil
	poll()
	if mm.calls != 0 || directory.checked[reader] != 77 || !delivery.AudienceRevoked(core.snapshot.Sessions[0].Runs[0].Deliveries) {
		t.Fatalf("revoked calculation: posts=%d, reader checked=%v", mm.calls, directory.checked[reader] == 77)
	}
	directory.blocked = ""
	poll()
	if mm.calls != 0 || len(core.attempts) != 1 {
		t.Fatal("restoring access reopened the revoked answer")
	}
	appendAccessPost(mm, key, strings.Repeat("s", 26), p.Actor, "@finance А за октябрь?", time.Now().UnixMilli())
	poll()
	if len(core.submitted) != 2 {
		t.Fatal("new request blocked")
	}
	finish("Разрешённый расчёт за октябрь")
	poll()
	poll()
	last := mm.posts[len(mm.posts)-1]
	if mm.calls != 1 || len(core.attempts) != 2 || last.ChannelID != key.Channel || last.RootID != key.Root || last.Message != "Разрешённый расчёт за октябрь" {
		t.Fatal("wrong delivery or duplicate")
	}
}
