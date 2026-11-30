package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

func readMethodLinks(t *testing.T, f reportTest, number int) []reportjob.PublicationEvent {
	t.Helper()
	j, err := openPublication(f.card)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.File.Close() }()
	input, err := os.Open(j.File.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	scanner := bufio.NewScanner(input)
	if !scanner.Scan() {
		t.Fatal("missing journal header")
	}
	var links []reportjob.PublicationEvent
	for scanner.Scan() {
		var event reportjob.PublicationEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if event.Stage == number && event.Action == "method-link" {
			links = append(links, event)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return links
}

func TestReportPreviouslyLinkedStageRecovery(t *testing.T) {
	for _, outcome := range []string{"pre-http-failure", "author-changed", "archive-missing", "uncertain-core-submit"} {
		t.Run(outcome, func(t *testing.T) {
			f, cards, checkpoint := chainedFixture(t)
			method := []byte("reviewed synthetic new program")
			card, post := chainedProposal(t, f, cards, method, "marker_size_rejected")
			before := len(f.api.snapshot.Sessions)
			attempts := len(f.api.attempts)
			f.api.failure = errors.New("synthetic client rejected before any core request")
			if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); err == nil || len(f.api.attempts) != attempts+1 || before != len(f.api.snapshot.Sessions) {
				t.Fatal("did not reproduce a local failure after linking and before creating a session", err)
			}
			first := f.api.attempts[attempts].Envelope
			links := readMethodLinks(t, f, card.Stage)
			if len(links) != 1 || links[0].Invocation != first.AccessContext.InvocationID.String() || links[0].PriorSHA != attachments.Hash(checkpoint) || links[0].Run != card.StoppedRun {
				t.Fatal("test did not establish the exact native writer transfer", links)
			}
			f.e.clear(f.key)
			if _, ok := f.e.get(f.key); ok {
				t.Fatal("in-memory submission survived process restart")
			}
			switch outcome {
			case "author-changed":
				for i := range f.mm.posts {
					if f.mm.posts[i].ID == post.ID {
						f.mm.posts[i].UserID = f.e.Bot.ID
					}
				}
			case "archive-missing":
				for i := range f.mm.posts {
					if f.mm.posts[i].ID == first.Report.Prior.Post {
						f.mm.posts[i].FileIDs = nil
					}
				}
			case "uncertain-core-submit":
				j, err := openPublication(f.card)
				if err != nil {
					t.Fatal(err)
				}
				err = j.Record(t.Context(), reportjob.PublicationEvent{Stage: card.Stage, Run: card.StoppedRun, Invocation: links[0].Invocation, Action: "method-submit", Digest: attachments.Hash([]byte("previously issued core submit"))})
				if closeErr := j.File.Close(); closeErr != nil || err != nil {
					t.Fatal("failed to stage the durable HTTP boundary", err, closeErr)
				}
			}
			err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if got := readMethodLinks(t, f, card.Stage); !slices.Equal(got, links) {
				t.Fatal("writer transfer changed or duplicated", got)
			}
			if outcome != "pre-http-failure" {
				if len(f.api.attempts) != attempts+1 || len(f.api.snapshot.Sessions) != before {
					t.Fatal("re-created a session after losing the original proof", outcome)
				}
				return
			}
			if err != nil || len(f.api.attempts) != attempts+2 || len(f.api.snapshot.Sessions) != before+1 {
				t.Fatal("exact pre-HTTP failure did not resume once", err)
			}
			now := f.api.attempts[attempts+1].Envelope
			if now.AccessContext.InvocationID != first.AccessContext.InvocationID || now.Anchor != post.ID || now.Report.Prior == nil || *now.Report.Prior != *first.Report.Prior || now.Report.Method.To != card.To || !now.Report.Method.Match(*first.Report.Method) {
				t.Fatal("changed report identity or source after restart")
			}
			f.e.clear(f.key)
			methodThread(t, f)
			if len(f.api.attempts) != attempts+2 || len(f.api.snapshot.Sessions) != before+1 {
				t.Fatal("accepted Core run was submitted twice")
			}
			s, r, token := f.stage(t)
			if status, data := f.call(t, s.ID, r.ID, token, "method", "", nil); status != http.StatusOK || !bytes.Equal(data, method) {
				t.Fatal("new stage did not receive the reviewed method", status)
			}
			f.api.decisions = nil
			if status, data := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); status != http.StatusOK || !bytes.Equal(data, checkpoint) || !slices.Equal(f.api.decisions, []string{"restore", "restore"}) {
				t.Fatal("source failed to authorize the original checkpoint twice", status, f.api.decisions)
			}
			next := methodCheckpoint(t, f, card.Stage, int(card.Position)+1)
			publishMethodResult(t, f, reportjob.CheckpointName, next)
			methodThread(t, f)
			last := f.api.attempts[len(f.api.attempts)-1].Envelope
			if last.Report.Number != card.Stage+1 || last.Report.Prior.SHA != attachments.Hash(next) || last.Report.Prior.Position != card.Position+1 || len(f.api.snapshot.Sessions) != before+2 {
				t.Fatal("next stage failed to follow exactly the new native receipt")
			}
		})
	}
}
