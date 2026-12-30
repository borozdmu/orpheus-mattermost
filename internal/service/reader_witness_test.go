package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

type claimProbe struct {
	*readerCore
	callback func(agentcontract.ReplyDelivery) error
}

func (p *claimProbe) RecordDelivery(ctx context.Context, sid, rid string, id uuid.UUID, u api.DeliveryUpdate) (api.DeliveryDecision, error) {
	if u.Action == "claim" {
		b := agentcontract.ReplyDelivery{SessionID: uuid.MustParse(sid), RunID: uuid.MustParse(rid), FinalMessageID: uuid.MustParse(p.snapshot.Sessions[0].Runs[0].FinalMessageID), AttemptID: id, TextSHA256: *u.TextSHA256}
		if err := p.callback(b); err != nil {
			return api.DeliveryDecision{}, err
		}
	}
	return p.readerCore.RecordDelivery(ctx, sid, rid, id, u)
}
func TestReaderBoundWitness(t *testing.T) {
	for _, minute := range []int{48, 53} {
		for _, seconds := range []int{1199, 1200, 1201} {
			t.Run(fmt.Sprintf("%d_%d", minute, seconds), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					e, c, m, k, w := replyFixture(t, minute)
					ctx := t.Context()
					if err := e.Thread(ctx, w, k, m.channel, true); err != nil {
						t.Fatal(err)
					}
					_, a, err := readerInput(k, c.snapshot.Sessions[0])
					if err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Duration(seconds) * time.Second)
					e = restartReader(e)
					if minute == 48 {
						c.sign("question_only", k.Channel)
					} else {
						c.sign("author_sources", m.dm.ID)
					}
					handler := audienceConfirmationHandler(nil, e.confirmExternal, nil)
					var replay []byte
					client := &http.Client{Transport: localRoundTrip(func(req *http.Request) (*http.Response, error) {
						rec := httptest.NewRecorder()
						handler.ServeHTTP(rec, req)
						replay = bytes.Clone(rec.Body.Bytes())
						return rec.Result(), nil
					})}
					const url = "https://receiver.invalid/internal/audience/confirm"
					secret := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
					var delivered agentcontract.ReplyDelivery
					good := 0
					probe := &claimProbe{readerCore: c}
					e.API = probe
					probe.callback = func(b agentcontract.ReplyDelivery) error {
						wrong := b
						wrong.AttemptID = uuid.New()
						if _, err := agentcontract.ConfirmReplyDelivery(ctx, client, url, secret, a, wrong); err == nil {
							t.Fatal("unrelated claim")
						}
						wrong = b
						wrong.FinalMessageID = uuid.New()
						if _, err := agentcontract.ConfirmReplyDelivery(ctx, client, url, secret, a, wrong); err == nil {
							t.Fatal("other output")
						}
						c.denied = true
						if _, err := agentcontract.ConfirmReplyDelivery(ctx, client, url, secret, a, b); err == nil {
							t.Fatal("revoked")
						}
						c.denied = false
						if seconds > 1200 {
							if _, err := agentcontract.Confirm(ctx, client, url, secret, a); err == nil {
								t.Fatal("admitted expired request")
							}
						}
						got, err := agentcontract.ConfirmReplyDelivery(ctx, client, url, secret, a, b)
						if err != nil || got.Binding != b {
							t.Fatal("valid signed confirmation rejected", err)
						}
						good++
						delivered = b
						replayClient := &http.Client{Transport: localRoundTrip(func(req *http.Request) (*http.Response, error) {
							return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(replay))}, nil
						})}
						if _, err := agentcontract.Confirm(ctx, replayClient, url, secret, a); err == nil {
							t.Fatal("delivery proof used for admission")
						}
						if _, err := agentcontract.ConfirmActive(ctx, replayClient, url, secret, a); err == nil {
							t.Fatal("delivery proof used as active run")
						}
						return nil
					}
					if err := e.Thread(ctx, w, k, m.channel, true); err != nil {
						t.Fatal(err)
					}
					if _, err := agentcontract.ConfirmReplyDelivery(ctx, client, url, secret, a, delivered); err == nil {
						t.Fatal("confirmation outside claim")
					}
					for range 2 {
						_ = restartReader(e).Thread(ctx, w, k, m.channel, true)
					}
					if good != 1 || c.receipts != 1 || len(c.attempts) != 1 || m.calls != 1 {
						t.Fatalf("witness=%d receipts=%d submissions=%d sends=%d", good, c.receipts, len(c.attempts), m.calls)
					}
				})
			})
		}
	}
}
