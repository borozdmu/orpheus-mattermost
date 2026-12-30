package service

import (
	"fmt"
	"strings"
	"testing"
)

// The first original is a reply, the second is itself the thread root.
// Lost accept and write responses must not create another run or post.
func TestAfter86Originals(t *testing.T) {
	pair := startup86Fixture()
	for i, minute := range []int{48, 53} {
		t.Run(fmt.Sprintf("13%02d", minute), func(t *testing.T) {
			e, a, m, k, w := currentReader(t, minute)
			src := pair.posts[i+1]
			if src.CreateAt != m.posts[1].CreateAt || src.ChannelID != k.Channel {
				t.Fatal("wrong original")
			}
			src.UserID, src.Message = m.posts[1].UserID, m.posts[1].Message
			k.Root = src.Root()
			m.posts[1] = src
			if src.RootID == "" {
				m.posts = m.posts[1:]
			}
			poll := func() error { return e.Thread(t.Context(), w, k, m.channel, true) }
			if poll() == nil || len(a.attempts) != 0 || m.calls != 0 {
				t.Fatal("admitted without a route")
			}
			e = restartReader(e)
			c := signedReader(t, minute, e, a, m, k, w)
			c.lost, m.loseReply = true, true
			for range 5 {
				_ = poll()
				e = restartReader(e)
			}
			if err := poll(); err != nil || c.choices != 1 || len(c.submitted) != 1 || c.claims != 1 || c.receipts != 1 || m.calls != 1 {
				t.Fatalf("unexpected recovery: %v", err)
			}
			session := c.snapshot.Sessions[0]
			env, task, err := readerInput(k, session)
			if err != nil || env.Anchor != src.ID || task.InvocationID != k.Invocation(src.ID) || task.Text != src.Message || len(session.Runs) != 1 {
				t.Fatal("lost original")
			}
			sent := m.posts[len(m.posts)-1]
			if minute == 53 {
				if len(m.posts) != 1 || len(m.private) != 1 || strings.Contains(m.posts[0].Message, c.answer) || m.private[0].ChannelID != m.dm.ID || m.private[0].RootID != "" {
					t.Fatal("private disclosure")
				}
				sent = m.private[0]
			} else if len(m.private) != 0 || sent.RootID != k.Root || sent.ChannelID != k.Channel || task.Audience.Complete || len(session.Services) != 0 {
				t.Fatal("wrong public route")
			}
			d := session.Runs[0].Deliveries
			if sent.Message != c.answer || len(d) != 1 || d[0].Status != "confirmed" || d[0].ReplyID == nil || *d[0].ReplyID != sent.ID {
				t.Fatal("missing unique receipt")
			}
		})
	}
}
