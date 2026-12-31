package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	api "github.com/orpheus-agents/orpheus/client"
)

type noReceiptWrite struct {
	recovery38Core
	t *testing.T
}

func (a noReceiptWrite) RecordDelivery(context.Context, string, string, uuid.UUID, api.DeliveryUpdate) (api.DeliveryDecision, error) {
	a.t.Fatal("verification tried to record a Core delivery")
	return api.DeliveryDecision{}, nil
}

// Generate the original signed input and the real native receipt. Remove the
// post-journaling admission marker and the simulated Core attempt before replay.
func TestFinanceReceiptSignal(t *testing.T)     { receiptSignal(t, "finance") }
func TestParticipantReceiptSignal(t *testing.T) { receiptSignal(t, "mark") }
func receiptSignal(t *testing.T, agent string) {
	for _, fault := range []string{
		"valid", "absent", "wrong_bot", "wrong_channel", "wrong_root", "wrong_run", "wrong_session", "wrong_post",
		"deleted", "edited", "extra_file", "missing_part", "missing_attachments", "partial", "duplicate", "unsigned", "core_confirmed",
		"wrong_input", "bad_signature", "duplicate_field", "wrong_case", "null_part", "wrong_kind", "colliding_id", "another_part",
	} {
		t.Run(fault, func(t *testing.T) {
			e, core, mm, key, w := participantFixture(t, agent)
			poll := func() error { return e.Thread(t.Context(), w, key, mm.channel, true) }
			if err := poll(); err != nil || len(core.submitted) != 1 {
				t.Fatal("missing admission", err)
			}
			s := &core.snapshot.Sessions[0]
			s.ExternalKey = key.External()
			r, m := &s.Runs[0], &s.Messages[len(s.Messages)-1]
			r.Status, m.Delivery = "cancelled", "rejected"
			if err := poll(); err != nil || mm.calls != 1 || len(r.Deliveries) != 1 {
				t.Fatal("missing original notice", err)
			}
			env, err := conversation.Decode(m.Metadata)
			if err != nil {
				t.Fatal(err)
			}
			env.CancellationJournal = false
			if fault == "unsigned" {
				env.AccessContext.InvocationID[0] ^= 1
			}
			if fault == "wrong_input" {
				m.ExternalKey = "foreign"
			}
			if fault == "bad_signature" {
				t.Setenv("ORPHEUS_AUDIENCE_SECRET", strings.Repeat("x", 32))
			}
			m.Metadata = testMetadata(env)
			if fault != "core_confirmed" {
				r.Deliveries = nil
			}
			before, _ := json.Marshal(s)
			post := &mm.posts[len(mm.posts)-1]
			id := post.ID
			other := strings.Repeat("x", 26)
			raw := post.Props[delivery.Property]
			var fields map[string]any
			if json.Unmarshal(raw, &fields) != nil {
				t.Fatal("no receipt")
			}
			switch fault {
			case "wrong_case":
				fields["RUN_ID"] = fields["run_id"]
				delete(fields, "run_id")
			case "null_part":
				fields["part"] = nil
			case "wrong_kind":
				fields["temporary"] = true
			case "colliding_id", "another_part":
				extra := *post
				extra.Props = map[string]json.RawMessage{}
				if fault == "another_part" {
					extra.ID = other
					extra.Props[delivery.Property] = json.RawMessage(strings.ReplaceAll(string(raw), `"part":0`, `"part":1`))
				}
				mm.posts = append(mm.posts, extra)
			case "absent":
				mm.posts = mm.posts[:1]
			case "wrong_bot":
				post.UserID = other
			case "wrong_channel":
				post.ChannelID = other
			case "wrong_root":
				post.RootID = other
			case "wrong_run":
				fields["run_id"] = other
			case "wrong_session":
				fields["session_id"] = other
			case "wrong_post":
				post.ID = key.Root
			case "deleted":
				post.DeleteAt = 1
			case "edited":
				post.EditAt = 1
			case "extra_file":
				post.FileIDs = []string{other}
			case "missing_part":
				delete(fields, "part")
			case "missing_attachments":
				delete(fields, "attachments")
			case "partial":
				fields["parts"] = 2
			case "duplicate":
				mm.posts = append(mm.posts, *post)
			}
			post.Props[delivery.Property], _ = json.Marshal(fields)
			if fault == "duplicate_field" {
				post.Props[delivery.Property] = json.RawMessage(`{"part":0,` + string(raw[1:]))
			}
			e.API = noReceiptWrite{recovery38Core{core}, t}
			e = restartReader(e)
			log := captureTrace(t, e)
			for range 3 {
				if err := poll(); err != nil && fault == "valid" {
					t.Fatal(err)
				}
			}
			assertUnchanged := func() {
				t.Helper()
				after, _ := json.Marshal(&core.snapshot.Sessions[0])
				if string(before) != string(after) || mm.calls != 1 || len(core.submitted) != 1 || core.cancelled != 0 {
					t.Fatal("write during verification")
				}
				if n, _ := log.count(t, env.Anchor, "delivery", "sent", "run_notice"); n != 0 {
					t.Fatal("verification reported as new send")
				}
			}
			assertUnchanged()
			verify := func() {
				t.Helper()
				n, event := log.count(t, env.Anchor, "delivery", "verified", "cancellation_receipt_verified")
				_, out, _ := e.queues()
				if n != 1 || event["bot_id"] != e.Bot.ID || event["chat_id"] != key.Channel || event["root_id"] != key.Root || event["run_id"] != r.ID || event["reply_id"] != id || out != 0 {
					t.Fatalf("verified=%d pending=%d repeated_posts=%d attempts=%d", n, out, mm.calls-1, len(r.Deliveries))
				}
			}
			if fault == "valid" {
				verify()
				post.ID = other
				if err := poll(); !errors.Is(err, delivery.ErrConflict) {
					t.Fatal("substituted receipt")
				}
				if _, out, _ := e.queues(); out != 1 {
					t.Fatal("replacement cleared pending")
				}
				log.one(t, env.Anchor, "delivery", "verified", "cancellation_receipt_verified")
				post.ID = id
				e = restartReader(e)
				log = captureTrace(t, e)
				if err := poll(); err != nil {
					t.Fatal(err)
				}
				verify()
				mm.posts = mm.posts[:1]
				if err := poll(); err != nil {
					t.Fatal(err)
				}
				if _, out, _ := e.queues(); out != 1 {
					t.Fatal("disappearance did not restore pending")
				}
				log.one(t, env.Anchor, "delivery", "uncertain", "send_unconfirmed")
				e = restartReader(e)
				log = captureTrace(t, e)
				if err := poll(); err != nil {
					t.Fatal(err)
				}
				log.one(t, env.Anchor, "delivery", "uncertain", "send_unconfirmed")
				mm.posts = append(mm.posts, *post)
				for range 2 {
					if err := poll(); err != nil {
						t.Fatal(err)
					}
				}
				verify()
				assertUnchanged()
				return
			}
			if n, _ := log.count(t, env.Anchor, "delivery", "verified", "cancellation_receipt_verified"); n != 0 {
				t.Fatal("false verification")
			}
			_, out, _ := e.queues()
			if (fault == "core_confirmed") != (out == 0) {
				t.Fatal("wrong pending state", out)
			}
		})
	}
}
