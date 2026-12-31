package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

const syntheticFailure = "Example model gateway 503\r\ntrace=NOTICE_TEST_38_X7"

type limitedNotice struct {
	*accessSource
	text string
}

func (m *limitedNotice) Create(_ context.Context, post mattermost.CreatePost) (mattermost.Post, error) {
	m.text = post.Message
	return mattermost.Post{}, &mattermost.HTTPError{Status: 429}
}

func TestHarnessFailureNoticeRecovery(t *testing.T) {
	const want = "При подготовке ответа произошёл сбой."
	for _, fault := range []string{"none", "before_send", "rate_limited", "lost_response"} {
		t.Run(fault, func(t *testing.T) {
			e, core, mm, _, key, _ := protectedFixture(t)
			skillDirectory(t)
			w := skillWorkflow(t, "counsel", "original", "", "", mm)
			key.Source = w.Mattermost.Source(e.Bot.ID)
			e.SourceID, e.Config.Workflows[0], e.API = key.Source, w, recovery38Core{core}
			trace := captureTrace(t, e)
			poll := func() error { return e.Thread(t.Context(), w, key, mm.channel, true) }
			if err := poll(); err != nil {
				t.Fatal(err)
			}
			s := &core.snapshot.Sessions[0]
			s.ExternalKey = key.External()
			run := &s.Runs[0]
			run.Status, run.Error, run.ErrorMessage = "failed", "harness_failed", syntheticFailure
			switch fault {
			case "before_send":
				mm.fail = true
				if err := poll(); err == nil || mm.calls != 0 || len(run.Deliveries) != 1 || run.Deliveries[0].Reason != "send_not_started" {
					t.Fatal("sent despite unavailable audience check")
				}
				mm.fail = false
				e = restartReader(e)
			case "rate_limited":
				limited := &limitedNotice{accessSource: mm}
				e.MM = limited
				if err := poll(); mattermost.Status(err) != 429 || mm.calls != 0 || len(run.Deliveries) != 1 || run.Deliveries[0].Reason != "send_rate_limited" {
					t.Fatal("rate limit not recorded", err)
				}
				if limited.text != want {
					t.Errorf("unexpected first send: %q", limited.text)
				}
				e.MM = mm
				e = restartReader(e)
			case "lost_response":
				e.MM = &lostNoticeResponse{accessSource: mm}
			}
			if err := poll(); err != nil || mm.calls != 1 || len(run.Deliveries) != 1 {
				t.Fatalf("posts=%d attempts=%d err=%v", mm.calls, len(run.Deliveries), err)
			}
			post := mm.posts[len(mm.posts)-1]
			if post.Message != want || post.RootID != key.Root {
				t.Errorf("unexpected run notice: %q", post.Message)
			}
			if fault == "lost_response" && run.Deliveries[0].Status != "uncertain" {
				t.Fatal("lost response was not held")
			}
			e.MM = mm
			for range 2 {
				e = restartReader(e)
				if err := poll(); err != nil {
					t.Fatal(err)
				}
			}
			d := run.Deliveries[0]
			if mm.calls != 1 || len(core.submitted) != 1 || e.outputQueue[run.ID] || d.Status != "confirmed" || d.ReplyID == nil || *d.ReplyID != post.ID {
				t.Fatal("notice duplicated or not reconciled")
			}
			trace.one(t, key.Root, "delivery", "sent", "run_notice")
			if strings.Contains(trace.String(), "NOTICE_TEST_38_X7") || run.ErrorMessage != syntheticFailure {
				t.Fatal("diagnostic copied into trace or changed in history")
			}
		})
	}
}

func TestFailureNoticeSurvivesReplay(t *testing.T) {
	for version := 1; version <= 4; version++ {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			e, api, mm, _, key := fixture(t)
			w := e.Config.Workflows[0]
			channel := mattermost.Channel{ID: key.Channel, Type: "O"}
			if err := e.Thread(t.Context(), w, key, channel, true); err != nil {
				t.Fatal(err)
			}
			s := &api.snapshot.Sessions[0]
			message := &s.Messages[len(s.Messages)-1]
			env, err := conversation.Decode(message.Metadata)
			if err != nil {
				t.Fatal(err)
			}
			if env.Render.Version != 4 {
				t.Fatalf("new run uses renderer %d", env.Render.Version)
			}
			env.Render.Version = version
			env.Render.MaxChars = 64
			message.Metadata = testMetadata(env)
			run := &s.Runs[0]
			run.Status, run.Error, run.ErrorMessage = "failed", "harness_failed", syntheticFailure
			// Seed immutable posts from the previous receiver, independently of Failure.
			want := "Run failed (harness_failed)."
			if version == 4 {
				want += "\n\n> Example model gateway 503\n> trace=NOTICE_TEST_38_X7"
			}
			parts := delivery.Parts(key, s.ID, run.ID, "run_status", want, env.Render, nil)
			for _, part := range parts {
				if _, err := mm.Create(t.Context(), mattermost.CreatePost{ChannelID: key.Channel, RootID: key.Root, Message: part.Text, Props: map[string]any{delivery.Property: part.Receipt}}); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				e = restartReader(e)
				if err := e.Thread(t.Context(), w, key, channel, true); err != nil {
					t.Fatal(err)
				}
			}
			a, err := delivery.NewAudit(mm.posts, key, mm.bot)
			if err != nil {
				t.Fatal(err)
			}
			if err := verifyRun(t.Context(), a, &exportSource{}, key, mm.bot, *s, *run); err != nil {
				t.Fatal(err)
			}
			if a.Complete() != nil || e.outputQueue[run.ID] || mm.calls != len(parts) || len(api.submitted) != 1 {
				t.Fatalf("replay duplicated post or run: posts=%d runs=%d", mm.calls, len(api.submitted))
			}
			if version == 4 {
				all := mm.posts
				mm.posts = all[:len(all)-1]
				if err := e.Thread(t.Context(), w, key, channel, true); err != nil || !e.outputQueue[run.ID] || mm.calls != len(parts) {
					t.Fatalf("incomplete notice: pending=%v posts=%d err=%v", e.outputQueue[run.ID], mm.calls, err)
				}
				mm.posts = all
				if err := e.Thread(t.Context(), w, key, channel, true); err != nil || e.outputQueue[run.ID] || mm.calls != len(parts) {
					t.Fatal("full history did not resolve pending notice")
				}
				mm.posts[len(mm.posts)-1].Message += "edited"
				if err := e.Thread(t.Context(), w, key, channel, true); !errors.Is(err, delivery.ErrConflict) || mm.calls != len(parts) {
					t.Fatal("edited fragment accepted or reissued", err)
				}
			}
		})
	}
}
