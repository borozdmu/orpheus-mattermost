package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

// Use the native MM decoder for the incomplete record. No network.
type statusMM struct {
	*readerMM
	status *currentRoster
}

func (s *statusMM) User(ctx context.Context, id string) (mattermost.User, error) {
	if _, bad := s.status.profiles[id]; bad {
		return s.status.User(ctx, id)
	}
	return s.readerMM.User(ctx, id)
}
func missingStatus(t *testing.T, m *readerMM, k conversation.Key, id string) *statusMM {
	s := &currentRoster{Client: mattermost.New("https://mm.invalid", "fictional", time.Second), t: t, channel: k.Channel, kind: m.channel.Type, ids: m.audience, profiles: map[string]string{id: fmt.Sprintf(`{"id":%q,"is_bot":false}`, id)}}
	s.HTTP.Transport = s
	return &statusMM{m, s}
}
func TestReviewedAuthorStatus(t *testing.T) {
	for _, minute := range []int{48, 53} {
		t.Run(fmt.Sprint(minute), func(t *testing.T) {
			e, _, m, k, w := currentReader(t, minute)
			src := m.posts[len(m.posts)-1]
			if _, err := e.readerQuestion(t.Context(), w, k, src); err != nil {
				t.Fatal("valid control", err)
			}
			e.MM = missingStatus(t, m, k, src.UserID)
			if _, err := e.readerQuestion(t.Context(), w, k, src); err == nil {
				t.Fatal("unconfirmed author accepted")
			}
			if len(m.private) != 0 || m.calls != 0 {
				t.Fatal("unexpected output")
			}
		})
	}
}
func TestReviewedUnrelatedQuestion(t *testing.T) {
	e, a, m, k, w := currentReader(t, 48)
	src := m.posts[1]
	src.ID = strings.Repeat("x", 26)
	m.posts[1] = src
	m.users = nil
	e.Replies = &ReplyAuthority{}
	e.MM = missingStatus(t, m, k, reader86)
	_ = e.Thread(t.Context(), w, k, m.channel, true)
	if len(a.attempts) != 0 || m.calls != 0 || len(m.private) != 0 {
		t.Fatal("unexpected admission")
	}
	e.MM = m
	if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil || len(a.attempts) != 1 || len(a.submitted) != 1 || a.submitted[0].Envelope.SingleReply || a.submitted[0].Envelope.AccessProof == nil {
		t.Fatal("ordinary path did not recover", err)
	}
}

func TestReviewedDirectoryDecision(t *testing.T) {
	for mode := range strings.FieldsSeq("unlinked false malformed duplicate wrong_request no_result http disabled unrelated") {
		t.Run(mode, func(t *testing.T) {
			fixtureOrigins(t)
			e, api, m, key, w := currentReader(t, 48)
			m.users = nil
			ref := startup86Fixture().req.Posts[0]
			if key.Channel != ref.Channel {
				t.Fatal("wrong fixture channel")
			}
			key.Root = ref.Root
			if mode == "unrelated" {
				ref.ID = extra86
			}
			if mode != "false" {
				w.Access.IdentityProjection.Subjects = nil
			}
			if mode == "disabled" {
				t.Setenv("ORPHEUS_LIVE_AUDIENCE", "false")
			}
			accountDirectoryHTTP = &http.Client{Transport: localRoundTrip(func(req *http.Request) (*http.Response, error) {
				defer func() { _ = req.Body.Close() }()
				var in struct {
					ID     string `json:"request_id"`
					Method string `json:"method"`
				}
				if json.NewDecoder(req.Body).Decode(&in) != nil {
					t.Fatal("request")
				}
				if mode == "false" && in.Method != "external.confirm_audience" {
					t.Fatal("wrong method")
				}
				status := 200
				field := `,"result":null`
				switch mode {
				case "false":
					field = `,"result":false`
				case "malformed":
					field = `,"result":{}`
				case "duplicate":
					field += field
				case "wrong_request":
					in.ID = "different"
				case "no_result":
					field = ""
				case "http":
					status = 503
				}
				raw := fmt.Sprintf(`{"ok":true,"request_id":%q%s}`, in.ID, field)
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(raw))}, nil
			})}
			ids, _, err := e.confirmInputAudience(t.Context(), w, key, ref.ID)
			if err == nil || len(ids) != 0 || errors.Is(err, errReaderMismatch) != (mode == "unlinked" || mode == "false") {
				t.Fatal("wrong selection", err)
			}
			if len(api.attempts) != 0 || m.calls != 0 {
				t.Fatal("unexpected admission or output")
			}
		})
	}
}

func TestReviewedOff(t *testing.T) {
	fixtureOrigins(t)
	t.Setenv("ORPHEUS_MM_REPLY_EVIDENCE", "")
	t.Setenv("ORPHEUS_MM_REPLY_REVIEW_PUBLIC_KEY", "")
	for i, minute := range []int{48, 53} {
		t.Run(fmt.Sprint(minute), func(t *testing.T) {
			e, a, m, k, w := currentReader(t, minute)
			e.Replies = loadReplyAuthority()
			ref := startup86Fixture().posts[i+1]
			ref.UserID, ref.Message = m.posts[1].UserID, m.posts[1].Message
			k.Root = ref.Root()
			m.posts[1] = ref
			if i == 1 {
				m.posts = m.posts[1:]
			}
			if e.Replies != nil || !reviewedQuestion(k, ref.ID) {
				t.Fatal("wrong fixture")
			}
			for range 2 {
				_ = e.Thread(t.Context(), w, k, m.channel, true)
				e = restartReader(e)
			}
			if len(a.attempts) != 0 || m.calls != 0 || len(m.private) != 0 {
				t.Fatal("unreviewed delivery")
			}
			m.users = nil
			if err := e.Thread(t.Context(), w, k, m.channel, true); err != nil || len(a.submitted) != 1 || a.submitted[0].Envelope.SingleReply || a.submitted[0].Envelope.AccessProof == nil {
				t.Fatal("verified group did not recover", err)
			}
			finishOrdinary(a, k)
			for range 2 {
				e = restartReader(e)
				_ = e.Thread(t.Context(), w, k, m.channel, true)
			}
			if len(a.attempts) != 1 || m.calls != 1 || len(m.private) != 0 || m.posts[len(m.posts)-1].RootID != k.Root {
				t.Fatal("ordinary replay")
			}
		})
	}
}
