package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
)

type stagedRefusalSource struct {
	localSource
	phase    string
	attempts int
	hidden   *mattermost.Post
}

func (m *stagedRefusalSource) Post(ctx context.Context, id string) (mattermost.Post, error) {
	if m.phase == "before" && len(m.refusals) > 0 {
		return mattermost.Post{}, context.Canceled
	}
	return m.localSource.Post(ctx, id)
}

func (m *stagedRefusalSource) SaveAccessRefusal(ctx context.Context, bot, thread string, hashes []string) error {
	if m.phase == "storage" && len(m.refusals[thread]) > 0 {
		return errors.New("attempt write unavailable")
	}
	return m.localSource.SaveAccessRefusal(ctx, bot, thread, hashes)
}

func (m *stagedRefusalSource) Create(ctx context.Context, p mattermost.CreatePost) (mattermost.Post, error) {
	m.attempts++
	switch m.phase {
	case "limited":
		return mattermost.Post{}, &mattermost.HTTPError{Status: 429}
	case "unknown":
		return mattermost.Post{}, context.DeadlineExceeded
	}
	post, err := m.localSource.Create(ctx, p)
	if m.phase == "lost" && err == nil {
		m.hidden = &post
		m.posts = m.posts[:len(m.posts)-1]
		return mattermost.Post{}, context.DeadlineExceeded
	}
	return post, err
}

func TestMarkRefusalStage(t *testing.T) {
	for _, phase := range []string{"before", "storage", "limited", "unknown", "lost"} {
		t.Run(phase, func(t *testing.T) {
			e, c, m, p, d := currentReaders(t, "mark", "")
			e.Bot.Username = "mark"
			m.channel.Type = "D"
			m.audience = []string{e.Bot.ID, p.Actor}
			e.Config.Workflows[0].DirectMessages = true
			e.Config.AccessNoticesFrom = time.UnixMilli(1)
			w, err := e.Config.Route(p.Chat, "D")
			if w == nil || err != nil {
				t.Fatal(err)
			}
			key := conversation.Key{Source: e.SourceID, Workflow: w.ID, Channel: p.Chat, Root: p.RootID}
			e.API = recovery38Core{c}
			sink := &stagedRefusalSource{localSource: localSource{m}, phase: phase}
			e.MM = sink
			c.failure = &orpheus.Error{Status: 403, Code: "service_access_denied"}
			m.posts[0].Message = "@mark Отчёт"
			poll := func() error { return e.Thread(t.Context(), *w, key, m.channel, true) }
			if err := poll(); err == nil || len(m.refusals[key.External()]) == 0 || len(m.posts) != 1 {
				t.Fatal("missing refusal boundary", err)
			}
			if phase == "storage" {
				e = restartReader(e)
				if err := poll(); err == nil || sink.attempts != 0 {
					t.Fatal("storage failure lost after restart")
				}
			}
			sink.phase = ""
			restart := func() {
				t.Helper()
				e = restartReader(e)
				if err := poll(); err != nil || len(c.attempts) != 1 || len(c.submitted) != 0 {
					t.Fatal("refusal replay", err)
				}
			}
			if phase == "before" || phase == "storage" {
				if sink.attempts != 0 {
					t.Fatal("attempt without durable mark")
				}
				d.cards[p.Actor] = 77
				restart()
				d.cards[p.Actor] = 42
				m.audience = append(m.audience, strings.Repeat("n", 26))
				e = restartReader(e)
				if err := poll(); err == nil || len(c.attempts) != 1 {
					t.Fatal("unconfirmed roster treated as delivered")
				}
				m.audience = m.audience[:2]
				if sink.attempts != 0 {
					t.Fatal("recipient changed")
				}
			}
			trace := captureTrace(t, e)
			restart()
			restart()
			want := 1
			if phase == "limited" {
				want = 2
			}
			if phase == "unknown" || phase == "lost" {
				if len(m.posts) != 1 || sink.attempts != 1 || !strings.Contains(trace.String(), "send_unconfirmed") || strings.Contains(trace.String(), `"result":"sent"`) {
					t.Fatal("unknown attempt repeated or settled")
				}
				if phase == "unknown" {
					return
				}
				m.posts = append(m.posts, *sink.hidden)
				trace.Reset()
				restart()
				if strings.Contains(trace.String(), "send_unconfirmed") {
					t.Fatal("visible receipt ignored")
				}
			}
			if len(m.posts) != 2 || sink.attempts != want || m.posts[1].Message != "Для этого запроса нет доступа. Обратитесь к администратору." || m.posts[1].ChannelID != key.Channel || m.posts[1].RootID != key.Root {
				t.Fatal("wrong notice count, recipient or content")
			}
		})
	}
}
