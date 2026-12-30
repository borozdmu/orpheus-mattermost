package service

import (
	"crypto/ed25519"
	"fmt"
	"testing"
	"time"
)

func TestCounselRouteOperator(t *testing.T) {
	previous := startupPin
	startupPin = testPin()
	t.Cleanup(func() { startupPin = previous })
	for i, minute := range []int{48, 53} {
		t.Run(fmt.Sprintf("13%02d", minute), func(t *testing.T) {
			e, a, m, k, w := currentReader(t, minute)
			e.Bot.IsBot = true
			pair := startup86Fixture()
			src := pair.posts[i+1]
			src.UserID, src.Message = m.posts[1].UserID, m.posts[1].Message
			k.Root = src.Root()
			m.posts[1] = src
			if i == 1 {
				m.posts = m.posts[1:]
			}
			dir := t.TempDir()
			e.Config.WorkflowsDir = dir
			marker := request{Phase: "released", Operation: sum([]byte("op")), Nonce: sum([]byte("boot"))}
			saveStartup(t, dir, marker)
			marker.Posts = pair.req.Posts
			for j := range marker.Posts {
				marker.Posts[j].Bot = e.Bot.ID
			}
			q, err := e.readerQuestion(t.Context(), w, k, src)
			if err != nil {
				t.Fatal(err)
			}
			pub, key, _ := ed25519.GenerateKey(nil)
			_, wrong, _ := ed25519.GenerateKey(nil)
			e.Replies = &ReplyAuthority{t.TempDir(), pub}
			now := time.Now().Unix()
			d := routeDecision{Transition: marker, Index: i + 1, Author: q.Author, QuestionSHA256: sum([]byte(src.Message)), Scope: "question_only", Destination: k.Channel, Issued: now, Until: now + 600}
			mode, dm := "public_text", ""
			if i == 1 {
				mode, dm = "author_dm", m.dm.ID
				d.Scope, d.Destination = "author_sources", dm
			}
			ctx := t.Context()
			signs := 0
			sign := func(_ ed25519.PublicKey, b []byte) ([]byte, error) { signs++; return ed25519.Sign(key, b), nil }
			for _, change := range []func(*routeDecision){
				func(x *routeDecision) { x.Transition.Operation = sum([]byte("different")) },
				func(x *routeDecision) { x.Transition.Nonce = sum([]byte("different")) },
				func(x *routeDecision) { x.Transition.Posts = x.Transition.Posts[:1] },
				func(x *routeDecision) { x.Index = 2 - i },
				func(x *routeDecision) { x.Author.PrincipalID += "x" },
				func(x *routeDecision) { x.QuestionSHA256 = sum([]byte(src.Message + " ")) },
				func(x *routeDecision) { x.Destination = e.Bot.ID },
				func(x *routeDecision) { x.Until = x.Issued + 1201 },
			} {
				bad := d
				change(&bad)
				if e.approveRoute(ctx, bad, sign) == nil || signs != 0 {
					t.Fatal("unreviewed route signed")
				}
			}
			if e.approveRoute(ctx, d, func(_ ed25519.PublicKey, b []byte) ([]byte, error) { return ed25519.Sign(wrong, b), nil }) == nil {
				t.Fatal("wrong issuer")
			}
			if e.approveRoute(ctx, d, func(_ ed25519.PublicKey, b []byte) ([]byte, error) {
				m.posts[len(m.posts)-1].EditAt = 1
				return ed25519.Sign(key, b), nil
			}) == nil {
				t.Fatal("changed original")
			}
			m.posts[len(m.posts)-1] = src
			if err = e.approveRoute(ctx, d, sign); err != nil {
				t.Fatal("operator refused", err)
			}
			if got, target, err := e.Replies.ChooseReply(ctx, q); err != nil || got != mode || target != dm {
				t.Fatal("consumer refused")
			}
			d.RenewExpired = true
			if e.approveRoute(ctx, d, sign) == nil {
				t.Fatal("overwriting live decision")
			}
			d.RenewExpired = false
			if e.approveRoute(ctx, d, sign) == nil || signs != 1 || m.calls != 0 || len(a.attempts) != 0 {
				t.Fatal("repeat, submission or post")
			}
		})
	}
}
