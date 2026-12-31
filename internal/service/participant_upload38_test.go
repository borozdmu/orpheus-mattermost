package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	api "github.com/orpheus-agents/orpheus/client"
)

// The sealed relay and native file/post transport are in memory. An upload
// and its real post share the claim. An upload alone is never a receipt.
func TestParticipantUpload38(t *testing.T) {
	for _, fault := range []string{"ok", "no_claim", "wrong_route", "denied", "lost_denial", "after_upload", "lost upload", "read_unavailable", "temporary", "pending_other", "uncertain_other"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			e, core, source, _, key := fixture(t)
			mm := &originalTestMM{originalReceiptSource: originalReceiptSource{source}, fault: fault}
			e.MM = mm
			journal := &lossJournal38{recovery38Core: recovery38Core{&accessAPI{fakeAPI: core}}, offline: fault == "no_claim"}
			run := conversation.Run{ID: "r", Status: "completed", Hooks: []conversation.Hook{{Name: "after_run", Status: "completed", Completeness: "complete"}}}
			core.snapshot.Sessions = []conversation.Session{{ID: "s", Runs: []conversation.Run{run}}}
			rows := func() []api.DeliveryAttempt { return core.snapshot.Sessions[0].Runs[0].Deliveries }
			if strings.HasSuffix(fault, "_other") {
				status := api.DeliveryAttemptStatus("sending")
				if fault == "uncertain_other" {
					status = "uncertain"
				}
				core.snapshot.Sessions[0].Runs[0].Deliveries = []api.DeliveryAttempt{{PartID: strings.Repeat("a", 64), Status: status, Reason: "send_unconfirmed", Parts: 1}}
			}
			env := input("initial")
			env.Channel = key.Channel
			env.Request.Limits = config.Files{MaxOutputFiles: 2, MaxOutputBytes: 100}
			file := attachments.Artifact{ArtifactID: strings.Repeat("b", 64), Name: "one.txt", SHA256: attachments.Hash([]byte("one")), Size: 3}
			manifest, _ := json.Marshal(localManifest{Schema: 1, SessionID: "s", RunID: "r", Stage: "sealed", Files: []attachments.Artifact{file}})
			relay := &http.Client{Transport: localRoundTrip(func(req *http.Request) (*http.Response, error) {
				data := manifest
				switch req.URL.Path {
				case "/manifest":
				case "/read":
					data = []byte("one")
				default:
					t.Fatal("unexpected relay operation")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
			})}
			checks := 0
			publish := func(first bool) error {
				p := &delivery.Publisher{MM: mm, Key: key, BotID: mm.bot, Journal: journal, Attempts: slices.Clone(rows()), Posts: mm.posts}
				p.BeforeClaim = func(context.Context) error {
					if first && fault == "wrong_route" {
						return delivery.ErrBinding
					}
					return nil
				}
				p.BeforeCreate = func(context.Context) error {
					checks++
					if len(rows()) != 1 || rows()[0].Status != "sending" {
						t.Fatal("checked without durable claim")
					}
					if first {
						switch fault {
						case "read_unavailable", "temporary":
							return delivery.ErrCheckUnavailable
						case "lost_denial":
							journal.offline = true
							return delivery.ErrAudienceRevoked
						case "denied":
							return delivery.ErrAudienceRevoked
						case "after_upload":
							if mm.uploads > 0 {
								return delivery.ErrAudienceRevoked
							}
						}
					}
					return nil
				}
				out, err := e.projectLocalOutput(ctx, p, core.snapshot.Sessions[0], run, env, relay, true)
				if err != nil {
					return err
				}
				part := delivery.Parts(key, "s", "r", "answer", "ok", conversation.Render{Version: 1, MaxChars: 200}, out.Files)[0]
				return p.Publish(ctx, part)
			}
			err := publish(true)
			t.Logf("steps=%v checks=%d uploads=%d posts=%d", journal.actions, checks, mm.uploads, mm.calls)
			switch fault {
			case "ok":
				if err != nil || mm.uploads != 1 || mm.calls != 1 || checks != 2 || len(rows()) != 1 || rows()[0].Status != "confirmed" {
					t.Fatal("unconfirmed", err)
				}
				if err = publish(false); err != nil || mm.uploads != 1 || mm.calls != 1 {
					t.Fatal("repeated", err)
				}
			case "read_unavailable", "temporary":
				if !errors.Is(err, delivery.ErrCheckUnavailable) || mm.uploads != 0 || mm.calls != 0 || len(rows()) != 1 || rows()[0].Reason != "send_not_started" {
					t.Fatal("lost temporary hold", err)
				}
				if fault == "temporary" {
					// The receipt is already committed when MM cannot read the
					// attachment link. Recover by checking that exact post.
					if err = publish(false); err == nil || mm.lookups != 1 || mm.uploads != 1 || mm.calls != 1 || len(rows()) != 1 || rows()[0].Status != "confirmed" {
						t.Fatal("missing post-write read failure", err)
					}
					mm.fault = ""
				}
				if err = publish(false); err != nil || mm.uploads != 1 || mm.calls != 1 {
					t.Fatal("not recovered", err)
				}
				post := mm.posts[len(mm.posts)-1]
				restart := &delivery.Publisher{MM: mm, Key: key, BotID: mm.bot, Journal: journal, Attempts: slices.Clone(rows()), Posts: mm.posts}
				files, err := restart.ConfirmedLocalFiles(ctx, "s", "r", "answer")
				if err != nil || len(files) != 1 || files[0].SHA256 != file.SHA256 || files[0].ArtifactID != file.ArtifactID || len(post.FileIDs) != 1 || post.FileIDs[0] != files[0].FileID || rows()[0].ReplyID == nil || *rows()[0].ReplyID != post.ID || !slices.Equal(journal.actions, []string{"claim", "send_not_started", "claim", "receipt_verified"}) {
					t.Fatal("file identity or receipt changed", err)
				}
				t.Logf("same attachment verified, uploads=%d posts=%d steps=%v", mm.uploads, mm.calls, journal.actions)
			case "denied", "after_upload":
				if !errors.Is(err, delivery.ErrRejected) || !delivery.AudienceRevoked(rows()) || (mm.uploads == 1) != (fault == "after_upload") || mm.calls != 0 {
					t.Fatal("missing denial", err)
				}
			case "no_claim", "wrong_route":
				if err == nil || checks != 0 || mm.uploads != 0 || mm.calls != 0 {
					t.Fatal("unprotected check or upload")
				}
			default:
				if !errors.Is(err, delivery.ErrUnconfirmed) || mm.calls != 0 || (mm.uploads == 1) != (fault == "lost upload") {
					t.Fatal("unexpected outcome", err)
				}
				journal.offline = false
				steps, uploads, reads := len(journal.actions), mm.uploads, checks
				if err = publish(false); !errors.Is(err, delivery.ErrUnconfirmed) || mm.calls != 0 || mm.uploads != uploads || len(journal.actions) != steps || checks != reads {
					t.Fatal("retried unresolved attempt", err)
				}
			}
		})
	}
}
