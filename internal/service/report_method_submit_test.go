package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

func TestExpiredMethodRegistrationRefreshesOnlyBeforeHTTP(t *testing.T) {
	for _, sent := range []bool{false, true} {
		testName := "local-error"
		if sent {
			testName = "uncertain-dispatch"
		}
		t.Run(testName, func(t *testing.T) {
			f, cards, _ := chainedFixture(t)
			card, _ := chainedProposal(t, f, cards, []byte("approved date lookup"), "marker_size_rejected")
			f.api.failure = errors.New("pre-HTTP synthetic rejection")
			if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); err == nil {
				t.Fatal("missing first failure")
			}
			p, ok := f.e.get(f.key)
			if !ok {
				t.Fatal("missing frozen request")
			}
			before := len(f.api.attempts)
			p.Envelope.AccessContext.ContextObservedAt = time.Now().UTC().Add(-21 * time.Minute)
			if err := corporateAssignment(&p); err != nil {
				t.Fatal(err)
			}
			invocation := p.Envelope.AccessContext.InvocationID
			f.e.set(f.key, p)
			if sent {
				j, err := openPublication(f.card)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = j.File.Close() }()
				err = j.Record(t.Context(), reportjob.PublicationEvent{Stage: card.Stage, Run: card.StoppedRun, Invocation: invocation.String(), Action: "method-submit", Digest: attachments.Hash([]byte("prior exact request"))})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); err == nil {
				t.Fatal("expired request accepted")
			}
			if _, ok = f.e.get(f.key); ok {
				t.Fatal("kept expired signed request")
			}
			err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if sent {
				if err == nil || len(f.api.attempts) != before {
					t.Fatal("reconstructed a dispatched request", err)
				}
				return
			}
			if err != nil || len(f.api.attempts) != before+1 {
				t.Fatal("failed to refresh unsubmitted stage", err)
			}
			a := f.api.attempts[before].Envelope.AccessContext
			if a.InvocationID != invocation || time.Since(a.ContextObservedAt) > time.Minute {
				t.Fatal("did not issue fresh approval for the same invocation")
			}
		})
	}
}

type acceptedMethodLostReply struct{ *reportAPI }

func (a acceptedMethodLostReply) Submit(ctx context.Context, w config.Workflow, env conversation.Envelope, msgs []conversation.InputMessage, sid, rid, prev string) (conversation.Accepted, error) {
	card, err := loadReportCard()
	if err != nil {
		return conversation.Accepted{}, err
	}
	j, err := openPublication(card)
	if err != nil {
		return conversation.Accepted{}, err
	}
	defer func() { _ = j.File.Close() }()
	err = j.Record(ctx, reportjob.PublicationEvent{Stage: env.Report.Number, Run: env.Report.Method.StoppedRun, Invocation: env.AccessContext.InvocationID.String(), Action: "method-submit", Digest: attachments.Hash([]byte("frozen session request"))})
	if err != nil {
		return conversation.Accepted{}, err
	}
	_, err = a.reportAPI.Submit(ctx, w, env, msgs, sid, rid, prev)
	if err != nil {
		return conversation.Accepted{}, err
	}
	return conversation.Accepted{}, context.DeadlineExceeded
}

func TestDurableMethodRequestAcceptedBeforeLostReply(t *testing.T) {
	f, cards, _ := chainedFixture(t)
	card, _ := chainedProposal(t, f, cards, []byte("synthetic accepted method"), "marker_size_rejected")
	before := len(f.api.attempts)
	f.e.API = acceptedMethodLostReply{f.api}
	if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("lost response", err)
	}
	if len(f.api.attempts) != before+1 {
		t.Fatal("no accepted session")
	}
	f.e.clear(f.key)
	f.e.API = f.api
	methodThread(t, f)
	if len(f.api.attempts) != before+1 {
		t.Fatal("accepted stage was submitted twice")
	}
	f.stage(t)
	next := methodCheckpoint(t, f, card.Stage, int(card.Position)+1)
	publishMethodResult(t, f, reportjob.CheckpointName, next)
	methodThread(t, f)
	last := f.api.attempts[len(f.api.attempts)-1].Envelope.Report
	if len(f.api.attempts) != before+2 || last.Number != card.Stage+1 || last.Prior.SHA != attachments.Hash(next) {
		t.Fatal("lost native receipt or successor")
	}
}
