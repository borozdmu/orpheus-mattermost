package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
)

const ordinaryAnswer = "The independently authorized question was received."

func finishOrdinary(a *accessAPI, k conversation.Key) {
	s := &a.snapshot.Sessions[len(a.snapshot.Sessions)-1]
	s.ExternalKey = k.External()
	r := &s.Runs[len(s.Runs)-1]
	r.Status = "completed"
	r.FinalMessageID = uuid.NewString()
	s.Messages = append(s.Messages, conversation.Message{ID: r.FinalMessageID, RunID: r.ID, Kind: "answer", Role: "assistant", Text: ordinaryAnswer})
}

// No reviewer, no fallback. A second question becomes independently
// admissible when the remaining readers are confirmed and its author
// is still present. A departed author's input stays in the source.
func TestReaderOrdinaryWithoutReview(t *testing.T) {
	for _, minute := range []int{48, 53} {
		t.Run(fmt.Sprint(minute), func(t *testing.T) {
			e, a, m, k, w := currentReader(t, minute)
			m.channel.Type = "G"
			if err := e.Thread(t.Context(), w, k, m.channel, true); err == nil || len(a.attempts) != 0 || m.calls != 0 {
				t.Fatal("unexpected admission or group notice", err, m.calls)
			}
			second := strings.Repeat("x", 26)
			author := strings.Repeat("n", 26)
			appendAccessPost(m.accessSource, k, second, author, "@orpheus independent", m.posts[1].CreateAt+65000)
			m.users = nil
			m.audience = []string{m.bot, author}
			restart := func() {
				e = &Engine{Config: e.Config, MM: e.MM, API: a, Bot: e.Bot, Sandbox: e.Sandbox, SourceID: e.SourceID}
			}
			restart()
			err := e.Thread(t.Context(), w, k, m.channel, true)
			if len(a.submitted) != 1 || err != nil {
				t.Fatalf("independent admissions=%d attempts=%d sends=%d err=%v", len(a.submitted), len(a.attempts), m.calls, err)
			}
			input := a.submitted[0]
			if input.Envelope.Anchor != second || input.Envelope.AccessProof == nil || len(input.Envelope.TriggerIDs) != 1 || strings.Contains(joinedInput(input.Messages), "notice period") || strings.Contains(joinedInput(input.Messages), "PRIOR_CONTEXT_PRIVATE") {
				t.Fatal("mixed inputs or missing proof")
			}
			finishOrdinary(a, k)
			for range 3 {
				restart()
				err = e.Thread(t.Context(), w, k, m.channel, true)
			}
			if len(a.attempts) != 1 || m.calls != 1 || len(m.posts) != 4 || m.posts[3].RootID != k.Root || !strings.Contains(m.posts[3].Message, ordinaryAnswer) || len(m.private) != 0 {
				t.Fatalf("ordinary attempts=%d sends=%d err=%v", len(a.attempts), m.calls, err)
			}
			m.audience = append(m.audience, m.posts[1].UserID)
			restart()
			err = e.Thread(t.Context(), w, k, m.channel, true)
			if len(a.attempts) != 2 || len(a.submitted) != 2 || a.submitted[1].Envelope.Anchor != m.posts[1].ID || len(a.submitted[1].Envelope.TriggerIDs) != 1 || a.submitted[1].Envelope.AccessProof == nil {
				t.Fatalf("after return: admissions=%d sends=%d err=%v", len(a.submitted), m.calls, err)
			}
			finishOrdinary(a, k)
			for range 2 {
				restart()
				err = e.Thread(t.Context(), w, k, m.channel, true)
			}
			if err != nil || len(a.attempts) != 2 || m.calls != 2 || len(m.posts) != 5 || m.posts[4].RootID != k.Root || !strings.Contains(m.posts[4].Message, ordinaryAnswer) || len(m.private) != 0 {
				t.Fatalf("returned author's answer: attempts=%d calls=%d err=%v", len(a.attempts), m.calls, err)
			}
		})
	}
}

// Same author and same roster throughout. Only the inconsistent profile is
// repaired. Exercise the normal path with no individual decision configured.
func TestReaderOrdinaryAfterProfileRepair(t *testing.T) {
	for _, minute := range []int{48, 53} {
		t.Run(fmt.Sprint(minute), func(t *testing.T) {
			e, a, m, k, w := currentReader(t, minute)
			restart := func() error {
				e = &Engine{Config: e.Config, MM: e.MM, API: a, Bot: e.Bot, Sandbox: e.Sandbox, SourceID: e.SourceID}
				return e.Thread(t.Context(), w, k, m.channel, true)
			}
			if err := restart(); err == nil || len(a.attempts) != 0 || m.calls != 0 {
				t.Fatal("unconfirmed membership allowed", err)
			}
			second := strings.Repeat("x", 26)
			appendAccessPost(m.accessSource, k, second, m.posts[1].UserID, "@orpheus independent", m.posts[1].CreateAt+65000)
			if err := restart(); err == nil || len(a.attempts) != 0 || m.calls != 0 {
				t.Fatal("a second question is not a grant", err)
			}
			m.users = nil
			for i, id := range []string{m.posts[1].ID, second} {
				if len(a.submitted) == i {
					if err := restart(); err != nil {
						t.Fatalf("restored admission %d: %v", i, err)
					}
				}
				if len(a.submitted) != i+1 || len(a.attempts) != i+1 || a.submitted[i].Envelope.Anchor != id || len(a.submitted[i].Envelope.TriggerIDs) != 1 || a.submitted[i].Envelope.AccessProof == nil {
					t.Fatalf("ordinary request %d: admissions=%d attempts=%d", i, len(a.submitted), len(a.attempts))
				}
				finishOrdinary(a, k)
				if err := restart(); err != nil || m.calls != i+1 || m.posts[3+i].RootID != k.Root || !strings.Contains(m.posts[3+i].Message, ordinaryAnswer) {
					t.Fatalf("answer %d: calls=%d err=%v", i, m.calls, err)
				}
			}
			if err := restart(); err != nil || len(a.attempts) != 2 || len(m.private) != 0 || m.calls != 2 {
				t.Fatalf("replayed input or answer: attempts=%d sends=%d err=%v", len(a.attempts), m.calls, err)
			}
		})
	}
}
