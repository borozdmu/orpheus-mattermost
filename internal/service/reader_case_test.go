package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus/agentcontract"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

type readerMM struct {
	*accessSource
	dm        mattermost.Channel
	private   []mattermost.Post
	members   []string
	loseReply bool
}

func (m *readerMM) Channel(ctx context.Context, id string) (mattermost.Channel, error) {
	if id == m.dm.ID {
		return m.dm, nil
	}
	return m.accessSource.Channel(ctx, id)
}
func (m *readerMM) Audience(ctx context.Context, id string) ([]string, error) {
	if id == m.dm.ID {
		return m.members, nil
	}
	return m.accessSource.Audience(ctx, id)
}
func (m *readerMM) Post(_ context.Context, id string) (mattermost.Post, error) {
	for _, list := range [][]mattermost.Post{m.posts, m.private} {
		for _, post := range list {
			if post.ID == id {
				return post, nil
			}
		}
	}
	return mattermost.Post{}, errors.New("post not found")
}
func (m *readerMM) Posts(_ context.Context, id string, _ time.Time) ([]mattermost.Post, error) {
	if id != m.dm.ID {
		return nil, errors.New("unexpected history read")
	}
	return m.private, nil
}
func (m *readerMM) Create(ctx context.Context, p mattermost.CreatePost) (mattermost.Post, error) {
	if p.ChannelID == m.dm.ID {
		prior := m.posts
		m.posts = m.private
		defer func() { m.private, m.posts = m.posts, prior }()
	}
	r, err := m.fakeSource.Create(ctx, p)
	if m.loseReply {
		m.loseReply = false
		return mattermost.Post{}, errors.New("response lost")
	}
	return r, err
}

func currentReader(t *testing.T, minute int) (*Engine, *accessAPI, *readerMM, conversation.Key, config.Workflow) {
	t.Helper()
	e, a, mm, _, key, _ := protectedFixture(t)
	skillDirectory(t)
	w := skillWorkflow(t, "counsel", "original", "", "", mm)
	w.ID = agentcontract.CounselWorkflow
	w.Access.Namespace = "mattermost:" + w.ID
	w.DirectMessages = true
	w.GroupMessages = true
	w.IncludeIDs = nil
	e.Config.Workflows = []config.Workflow{w}
	e.SourceID = w.Mattermost.Source(e.Bot.ID)
	key.Source, key.Workflow = e.SourceID, w.ID
	mm.channel.TeamID = strings.Repeat("s", 26)
	root := mm.posts[0]
	if minute == 53 {
		key.Root = strings.Repeat("u", 26)
		mm.posts[0].ID = key.Root
	}
	mm.posts[0].Message = "PRIOR_CONTEXT_PRIVATE"
	other := strings.Repeat("n", 26)
	mm.audience = append(mm.audience, other)
	mm.users = map[string]mattermost.User{other: {ID: other, IsBot: true}}
	// The question author is still a member. A different reader has the wrong type.
	question := "@orpheus How long is a typical notice period?"
	id := strings.Repeat("q", 26)
	if minute == 53 {
		question = "@orpheus What is the notice period in my own agreement?"
		id = strings.Repeat("p", 26)
	}
	at := time.Date(2026, 12, 28, 13, minute, 0, 0, time.FixedZone("MSK", 10800)).UnixMilli()
	appendAccessPost(mm, key, id, root.UserID, question, at)
	m := &readerMM{accessSource: mm, dm: mattermost.Channel{ID: strings.Repeat("d", 26), Type: "D", Shared: mattermost.LocalChannel}, members: []string{mm.bot, root.UserID}}
	e.MM = m
	wf, err := w.ForChat(key.Channel)
	if err != nil {
		t.Fatal(err)
	}
	return e, a, m, key, wf
}
