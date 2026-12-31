package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

type financeView struct {
	*accessSource
	hidden string
}

func (v *financeView) Thread(ctx context.Context, id string) ([]mattermost.Post, error) {
	if v.hidden == id {
		return nil, &mattermost.HTTPError{Status: 404}
	}
	return v.accessSource.Thread(ctx, id)
}
func TestFinanceCancelEvidence(t *testing.T) { cancelEvidence(t, "finance") }
func TestParticipantCancellation(t *testing.T) {
	for _, agent := range []string{"devkord", "mark"} {
		t.Run(agent, func(t *testing.T) { cancelEvidence(t, agent) })
	}
}
func cancelEvidence(t *testing.T, agent string) {
	for _, mode := range []string{"new", "revoked", "confirmed", "uncertain", "missing", "invalid_reply", "invalid_attempt", "wrong_count", "wrong_reason", "conflict", "different_part", "delivered_input", "lost_admission"} {
		t.Run(mode, func(t *testing.T) {
			e, core, source, key, w := participantFixture(t, agent)
			mm := &financeView{accessSource: source}
			e.MM = mm
			poll := func() error { e = restartReader(e); return e.Thread(t.Context(), w, key, mm.channel, true) }
			check := func() {
				t.Helper()
				if err := poll(); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "revoked" {
				mm.audience = append(mm.audience, strings.Repeat("n", 26))
			}
			if mode == "lost_admission" {
				core.lost = true
				if poll() == nil {
					t.Fatal("expected lost reply")
				}
			} else {
				check()
			}
			if len(core.submitted) != 1 {
				t.Fatal("expected one admission")
			}
			s := &core.snapshot.Sessions[0]
			s.ExternalKey = key.External()
			r, m := &s.Runs[0], &s.Messages[len(s.Messages)-1]
			r.Status, r.CancelRequested, m.Delivery = "cancelled", true, "rejected"
			env, err := conversation.Decode(m.Metadata)
			if err != nil || !env.CancellationJournal {
				t.Fatal("missing admission marker")
			}
			legacy := func() { env.CancellationJournal = false; m.Metadata = testMetadata(env) }
			if mode == "revoked" {
				original := mm.audience
				mm.audience = mm.audience[:2]
				check()
				mm.audience = original
				check()
				if mm.calls != 0 || !delivery.AudienceRevoked(r.Deliveries) {
					t.Fatal("revocation not preserved")
				}
				return
			}
			if mode == "delivered_input" {
				legacy()
				m.Delivery = "delivered"
			}
			check()
			if mm.calls != 1 || len(r.Deliveries) != 1 || r.Deliveries[0].Status != "confirmed" || !strings.HasPrefix(mm.posts[len(mm.posts)-1].Message, "Run cancelled.") {
				t.Fatal("normal notice not confirmed")
			}
			a := &r.Deliveries[0]
			id := a.AttemptID
			if mode != "new" && mode != "lost_admission" {
				legacy()
			}
			switch mode {
			case "uncertain":
				a.Status, a.Reason, a.ReplyID = "uncertain", "send_unconfirmed", nil
			case "conflict":
				mm.posts[len(mm.posts)-1].Message += " changed"
				if err := poll(); !errors.Is(err, delivery.ErrConflict) || mm.calls != 1 {
					t.Fatal("conflict lost", err)
				}
				return
			case "invalid_attempt":
				a.AttemptID = uuid.Nil
				mm.posts = mm.posts[:1]
			case "wrong_count":
				a.Parts++
				mm.posts = mm.posts[:1]
			case "wrong_reason":
				a.Reason = "send_unconfirmed"
				mm.posts = mm.posts[:1]
			case "invalid_reply":
				a.ReplyID = new("bad")
				mm.posts = mm.posts[:1]
			case "different_part":
				a.PartID = strings.Repeat("1", 64)
				mm.posts = mm.posts[:1]
			case "missing":
				r.Deliveries = nil
				check()
				if _, out, _ := e.queues(); out != 0 || mm.calls != 1 || len(r.Deliveries) != 0 {
					t.Fatal("ignored original receipt")
				}
				mm.hidden = key.Root
				if err := poll(); mattermost.Status(err) != 404 || mm.calls != 1 {
					t.Fatal("missing 404", err)
				}
				mm.hidden = ""
				mm.posts = mm.posts[:1]
			default:
				mm.posts = mm.posts[:1]
			}
			check()
			check()
			_, out, _ := e.queues()
			if mm.calls != 1 || len(core.submitted) != 1 || core.cancelled != 0 {
				t.Fatal("action repeated", mm.calls)
			}
			switch mode {
			case "missing", "invalid_reply", "invalid_attempt", "wrong_count", "wrong_reason", "different_part":
				if out != 1 || mode == "missing" && len(r.Deliveries) != 0 {
					t.Fatal("unknown delivery lost")
				}
				if mode == "missing" {
					buf := captureTrace(t, e)
					e = restartReader(e)
					for range 2 {
						if err := e.Thread(t.Context(), w, key, mm.channel, true); err != nil {
							t.Fatal(err)
						}
					}
					buf.one(t, env.Anchor, "delivery", "uncertain", "send_unconfirmed")
					if n, _ := buf.count(t, env.Anchor, "delivery", "sent", "run_notice"); n != 0 {
						t.Fatal("false delivery trace")
					}
					next := strings.Repeat("q", 26)
					appendAccessPost(mm.accessSource, key, next, mm.posts[0].UserID, "@orpheus independent", time.Now().UnixMilli())
					check()
					if len(core.attempts) != 2 || core.attempts[1].Envelope.Anchor != next || core.attempts[1].Envelope.AccessProof == nil || mm.calls != 1 {
						t.Fatal("independent admission blocked")
					}
					finishOrdinary(core, key)
					check()
					check()
					_, out, _ = e.queues()
					if len(core.attempts) != 2 || mm.calls != 2 || mm.posts[len(mm.posts)-1].Message != ordinaryAnswer || len(core.snapshot.Sessions[0].Runs[0].Deliveries) != 0 || out != 1 {
						t.Fatal("independent answer or uncertainty lost")
					}
				}
			default:
				if out != 0 || len(r.Deliveries) != 1 || r.Deliveries[0].AttemptID != id || r.Deliveries[0].Status != "confirmed" {
					t.Fatal("confirmation not preserved", out)
				}
			}
		})
	}
}

// Route the synthetic Core snapshot by thread, leaving the historical run intact.
