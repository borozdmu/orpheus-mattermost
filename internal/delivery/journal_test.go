package delivery

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

type journalSource struct{ *fakeMM }

func (m journalSource) Create(ctx context.Context, in mattermost.CreatePost) (mattermost.Post, error) {
	_, err := m.fakeMM.Create(ctx, in)
	post := &m.posts[len(m.posts)-1]
	post.ID = fmt.Sprintf("%026d", m.calls)
	for _, file := range post.FileIDs {
		info := m.files[file]
		info.PostID = post.ID
		m.files[file] = info
	}
	if err != nil {
		return mattermost.Post{}, err
	}
	return *post, nil
}

// Real generated client, signed request editor and Publisher. The fake Core
// keeps only technical attempt fields, the fake MM can hide a committed post.
func TestSignedReceiptRecoveryAfterRestart(t *testing.T) {
	p, src, file := setup()
	mm := journalSource{src}
	secret := strings.Repeat("x", 40)
	t.Setenv("ORPHEUS_AUDIENCE_SECRET", secret)
	sid, rid := uuid.New(), uuid.New()
	parts := Parts(p.Key, sid.String(), rid.String(), "message", "PRIVATE_BODY"+strings.Repeat("x", 92), conversation.Render{Version: 2, MaxChars: 64}, file.Receipt.Attachments)
	parts[0].Receipt.Attachments[0].Name = "PRIVATE_FILENAME"
	if len(parts) != 2 {
		t.Fatal("missing second part")
	}
	var mu sync.Mutex
	state := map[string]api.DeliveryAttempt{}
	handler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		id, parseErr := uuid.Parse(r.Header.Get("Idempotency-Key"))
		var update api.DeliveryUpdate
		if err != nil || parseErr != nil || strings.Contains(string(raw), "PRIVATE") || strings.Contains(string(raw), secret) || r.URL.Path != agentcontract.DeliveryPath(sid, rid) || r.Header.Get("Authorization") != "Bearer synthetic" ||
			!agentcontract.VerifyAssignmentRequest(secret, r.URL.Path, id, sha256.Sum256(raw), r.Header.Get(agentcontract.AssignmentRequestHeader)) || json.Unmarshal(raw, &update) != nil {
			t.Error("unsafe or unsigned delivery call")
			w.WriteHeader(403)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		attempt, seen := state[update.PartID]
		send := false
		if !seen {
			if update.Action != "claim" {
				t.Error("outcome before claim")
			}
			attempt = api.DeliveryAttempt{AttemptID: id, PartID: update.PartID, Part: update.Part, Parts: update.Parts, Status: "sending", Reason: "send_unconfirmed"}
			send = true
		} else if update.Action != "claim" {
			if attempt.AttemptID != id {
				t.Error("wrong attempt")
			}
			attempt.Reason = api.DeliveryAttemptReason(update.Action)
			if update.Action == "receipt_verified" {
				attempt.Status = "confirmed"
				attempt.ReplyID = update.ReplyID
			} else {
				attempt.Status = "uncertain"
			}
		}
		state[update.PartID] = attempt
		_ = json.NewEncoder(w).Encode(api.DeliveryDecision{Attempt: attempt, Send: send})
	}))
	defer handler.Close()
	fresh := func(snapshot []api.DeliveryAttempt) *Publisher {
		client, err := orpheus.New(config.Config{Orpheus: config.Endpoint{BaseURL: handler.URL}}, "synthetic")
		if err != nil {
			t.Fatal(err)
		}
		pub := &Publisher{MM: mm, BotID: p.BotID, Key: p.Key, Journal: client, Attempts: slices.Clone(snapshot)}
		if err = pub.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		return pub
	}
	deliver := func(pub *Publisher) error {
		for _, part := range parts {
			if err := pub.Publish(t.Context(), part); err != nil {
				return err
			}
		}
		return nil
	}
	mm.lose = true
	first := fresh(nil)
	if err := deliver(first); !errors.Is(err, ErrUnconfirmed) || mm.calls != 1 || len(first.Attempts) != 1 || first.Attempts[0].Status != "uncertain" {
		t.Fatal("lost create was retried", err, mm.calls)
	}
	receipt := mm.posts[0]
	mm.posts = nil
	if _, err := fresh(first.Attempts).CheckLocalExport(sid.String(), rid.String(), "message"); !errors.Is(err, ErrUnconfirmed) {
		t.Fatal("hidden receipt permitted another upload", err)
	}
	// Even if replay has an outdated run snapshot, Core never grants a second creation.
	if err := deliver(fresh(first.Attempts)); !errors.Is(err, ErrUnconfirmed) || mm.calls != 1 {
		t.Fatal("hidden receipt retried", err, mm.calls)
	}
	withoutFiles := Parts(p.Key, sid.String(), rid.String(), "other", "private", conversation.Render{Version: 2, MaxChars: 64}, nil)[0]
	if err := fresh(nil).Publish(t.Context(), withoutFiles); err != nil || mm.calls != 2 {
		t.Fatal("other output blocked", err)
	}
	mm.posts = append(mm.posts, receipt)
	resumed := fresh(first.Attempts)
	if deleted, err := resumed.CheckLocalExport(sid.String(), rid.String(), "message"); err != nil || deleted {
		t.Fatal("existing receipt was ignored", err)
	}
	if err := deliver(resumed); err != nil || mm.calls != 3 || len(resumed.Attempts) != 2 {
		t.Fatal("receipt did not unlock remaining part", err, mm.calls)
	}
	for _, a := range resumed.Attempts {
		if a.Status != "confirmed" || a.ReplyID == nil {
			t.Fatal("missing receipt")
		}
	}
	if err := deliver(fresh(resumed.Attempts)); err != nil || mm.calls != 3 {
		t.Fatal("confirmed delivery repeated")
	}
	mm.posts = nil
	if err := deliver(fresh(resumed.Attempts)); err != nil || mm.calls != 3 {
		t.Fatal("deleted receipt caused resend")
	}
	if deleted, err := fresh(resumed.Attempts).CheckLocalExport(sid.String(), rid.String(), "message"); err != nil || !deleted {
		t.Fatal("deleted post caused another upload", err)
	}
	if err := fresh(nil).Publish(t.Context(), withoutFiles); err != nil || mm.calls != 3 {
		t.Fatal("stale snapshot caused resend")
	}
}
