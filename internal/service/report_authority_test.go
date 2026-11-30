package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

func testReportAssignment(t *testing.T, env conversation.Envelope) agentcontract.Assignment {
	t.Helper()
	a, err := agentcontract.Decode(*env.AccessContext.Assignment)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func saveTestReportAssignment(t *testing.T, env conversation.Envelope, a agentcontract.Assignment) {
	t.Helper()
	if err := a.Seal(os.Getenv("ORPHEUS_AUDIENCE_SECRET")); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	*env.AccessContext.Assignment = raw
}

func resealTestReport(t *testing.T, env conversation.Envelope) {
	t.Helper()
	a := testReportAssignment(t, env)
	a.InvocationID = env.AccessContext.InvocationID
	a.Confirmation.ObservedAt = env.AccessContext.ContextObservedAt
	saveTestReportAssignment(t, env, a)
}

func TestReportAuthorityInternalContinuationAndProtectedDelivery(t *testing.T) {
	f := reportExample(t)
	env := f.api.attempts[0].Envelope
	first := testReportAssignment(t, env)
	if first.ReportJob == nil || first.ReportJob.PreviousInvocationID != nil || first.ReportJob.InputSHA256 != agentcontract.ReportInputSHA256(f.api.attempts[0].Messages[0].Text) {
		t.Fatal("initial grant missing")
	}
	source := methodCheckpoint(t, f, 1, 17)
	publishMethodResult(t, f, reportjob.CheckpointName, source)
	if len(f.api.closures) != 0 {
		t.Fatal("checkpoint closed the job")
	}

	stored := &f.api.snapshot.Sessions[0]
	prior, err := contract(*stored, stored.Runs[0])
	if err != nil {
		t.Fatal(err)
	}
	first.Confirmation.ObservedAt = time.Now().UTC().Add(-30 * 24 * time.Hour)
	prior.AccessContext.ContextObservedAt = first.Confirmation.ObservedAt
	saveTestReportAssignment(t, prior, first)
	stored.Messages[0].Metadata = testMetadata(prior)
	reads := f.mm.reads
	f.mm.fail = true // current membership is unavailable
	t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", "https://unavailable.invalid")
	methodThread(t, f)
	if len(f.api.attempts) != 2 {
		t.Fatal("lost continuation")
	}
	second := testReportAssignment(t, f.api.attempts[1].Envelope)
	if second.ReportJob.PreviousInvocationID == nil || *second.ReportJob.PreviousInvocationID != first.InvocationID || second.ReportJob.BindingSHA256 != first.ReportJob.BindingSHA256 || second.InvocationID == first.InvocationID {
		t.Fatal("lost predecessor or fixed scope")
	}
	s, r, token := f.stage(t)
	for op, data := range map[string][]byte{"method": []byte("png"), "checkpoint": source} {
		if status, got := f.call(t, s.ID, r.ID, token, op, "", nil); status != 200 || !bytes.Equal(got, data) {
			t.Fatal(op, status)
		}
	}
	if f.mm.reads != reads {
		t.Fatal("rechecked recipients on internal read")
	}
	f.mm.fail = false
	f.mm.audience = append(f.mm.audience, strings.Repeat("n", 26))
	if code, _ := f.call(t, s.ID, r.ID, token, "result", reportjob.WorkbookName, methodWorkbook(t)); code != http.StatusForbidden || f.mm.uploads != 1 || f.mm.calls != 1 || len(f.api.closures) != 0 {
		t.Fatal("a protected file reached different recipients", code)
	}
}

func TestReportAuthorityClosure(t *testing.T) {
	for _, outcome := range []string{"delivered", "cancelled", "indeterminate-post", "unconfirmed-cancel"} {
		t.Run(outcome, func(t *testing.T) {
			f := reportExample(t)
			s, r, token := f.stage(t)
			switch outcome {
			case "delivered":
				publishMethodResult(t, f, reportjob.WorkbookName, methodWorkbook(t))
			case "indeterminate-post":
				f.mm.lostReply = true
				code, _ := f.call(t, s.ID, r.ID, token, "result", reportjob.WorkbookName, methodWorkbook(t))
				if code == http.StatusOK {
					t.Fatal("lost ack treated as receipt")
				}
				f.api.snapshot.Sessions[0].Runs[0].Status = "failed"
			case "cancelled", "unconfirmed-cancel":
				f.api.snapshot.Sessions[0].Runs[0].Status = "cancelled"
				f.api.snapshot.Sessions[0].Runs[0].CancelRequested = outcome == "cancelled"
			}
			f.api.closeError = context.DeadlineExceeded
			err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if outcome == "indeterminate-post" || outcome == "unconfirmed-cancel" {
				if len(f.api.closures) != 0 {
					t.Fatal("closed without positive evidence")
				}
				return
			}
			if !errors.Is(err, context.DeadlineExceeded) || len(f.api.closures) != 1 {
				t.Fatal("lost closure not retriable", err)
			}
			f.api.closeError = nil
			methodThread(t, f)
			methodThread(t, f)
			req := f.api.closures[0]
			if len(f.api.closures) != 2 || !reflect.DeepEqual(req, f.api.closures[1]) || req.Outcome != outcome || req.InvocationID != f.api.attempts[0].Envelope.AccessContext.InvocationID || len(f.api.attempts) != 1 || (outcome == "delivered") != (f.mm.uploads == 1) {
				t.Fatal("incorrect closure, new run, or repeated file")
			}
		})
	}
}

func TestReportAuthorityBootstrapsLegacyOnlyOnce(t *testing.T) {
	f := reportExample(t)
	s := &f.api.snapshot.Sessions[0]
	env, err := contract(*s, s.Runs[0])
	if err != nil {
		t.Fatal(err)
	}
	a := testReportAssignment(t, env)
	a.ReportJob = nil
	// The legacy assignment can be older than a short-lived stage credential.
	saveTestReportAssignment(t, env, a)
	s.Messages[0].Metadata = testMetadata(env)
	source := methodCheckpoint(t, f, 1, 13)
	publishMethodResult(t, f, reportjob.CheckpointName, source)
	a.Confirmation.ObservedAt = time.Now().UTC().Add(-48 * time.Hour)
	env.AccessContext.ContextObservedAt = a.Confirmation.ObservedAt
	saveTestReportAssignment(t, env, a)
	s.Messages[0].Metadata = testMetadata(env)
	before := f.mm.reads
	f.mm.fail = true
	if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); err == nil || len(f.api.attempts) != 1 {
		t.Fatal("legacy job skipped ordinary admission")
	}
	f.mm.fail = false
	methodThread(t, f)
	if f.mm.reads <= before || len(f.api.attempts) != 2 {
		t.Fatal("missing legacy migration")
	}
	pinned := testReportAssignment(t, f.api.attempts[1].Envelope)
	if pinned.ReportJob == nil || pinned.ReportJob.PreviousInvocationID != nil || pinned.InvocationID == a.InvocationID {
		t.Fatal("incorrect legacy bootstrap")
	}
	publishMethodResult(t, f, reportjob.CheckpointName, methodCheckpoint(t, f, 2, 18))
	f.mm.fail = true
	methodThread(t, f)
	child := testReportAssignment(t, f.api.attempts[2].Envelope)
	if child.ReportJob.PreviousInvocationID == nil || *child.ReportJob.PreviousInvocationID != pinned.InvocationID {
		t.Fatal("legacy report silently restarted")
	}
}

func TestReportAuthorityRejectsImplicitReinitialization(t *testing.T) {
	f := reportExample(t)
	publishMethodResult(t, f, reportjob.CheckpointName, methodCheckpoint(t, f, 1, 7))
	methodThread(t, f)
	publishMethodResult(t, f, reportjob.CheckpointName, methodCheckpoint(t, f, 2, 15))
	s := &f.api.snapshot.Sessions[1]
	p, err := contract(*s, s.Runs[0])
	if err != nil {
		t.Fatal(err)
	}
	a := testReportAssignment(t, p)
	a.ReportJob = nil
	saveTestReportAssignment(t, p, a)
	s.Messages[0].Metadata = testMetadata(p)
	if err = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); err == nil || len(f.api.attempts) != 2 || len(f.api.closures) != 0 {
		t.Fatal("bound history reopened without predecessor")
	}
}

func TestReportAuthorityDiagnosticNamesAcceptedAttempt(t *testing.T) {
	f, checkpoint := calculationStageTwo(t)
	s, r, _ := f.stage(t)
	last := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1]
	if last.ID != s.ID {
		t.Fatal("wrong latest stage")
	}
	failCalculationFixture(&last.Runs[0])
	methodThread(t, f)
	if len(f.api.attempts) != 3 {
		t.Fatal("missing diagnostic")
	}
	prev := f.api.attempts[1].Envelope
	next := f.api.attempts[2].Envelope
	a := testReportAssignment(t, next)
	if !next.Report.Diagnostic || next.Predecessor != r.ID || a.ReportJob.PreviousInvocationID == nil || *a.ReportJob.PreviousInvocationID != prev.AccessContext.InvocationID || *a.ReportJob.PreviousInvocationID == f.api.attempts[0].Envelope.AccessContext.InvocationID || *next.Report.Prior != *prev.Report.Prior {
		t.Fatal("diagnostic used checkpoint producer as its authority predecessor")
	}
	f.mm.fail = true
	child, attempt, cap := f.stage(t)
	if code, data := f.call(t, child.ID, attempt.ID, cap, "checkpoint", "", nil); code != 200 || !bytes.Equal(data, checkpoint) {
		t.Fatal("diagnostic lost its actual checkpoint", code)
	}
}

type reportWitnessAPI struct {
	*reportAPI
	check func(conversation.Envelope) error
}

func (w reportWitnessAPI) Submit(ctx context.Context, cfg config.Workflow, env conversation.Envelope, input []conversation.InputMessage, sid, rid, pred string) (conversation.Accepted, error) {
	if err := w.check(env); err != nil {
		return conversation.Accepted{}, err
	}
	return w.reportAPI.Submit(ctx, cfg, env, input, sid, rid, pred)
}

func TestReportAuthorityDistinctCoreWitness(t *testing.T) {
	f := reportExample(t)
	m := Manager{connections: map[config.Endpoint]connection{f.w.Mattermost: {runtime: &Runtime{Engine: f.e}}}}
	server := httptest.NewServer(m.Handler())
	defer server.Close()
	endpoint := server.URL + "/internal/audience/confirm"
	secret := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
	witness := func(a agentcontract.Assignment, stage bool) error {
		if stage {
			_, err := agentcontract.ConfirmReportStage(t.Context(), server.Client(), endpoint, secret, a)
			return err
		}
		_, err := agentcontract.Confirm(t.Context(), server.Client(), endpoint, secret, a)
		return err
	}
	first := testReportAssignment(t, f.api.attempts[0].Envelope)
	if err := witness(first, false); err != nil {
		t.Fatal("initial full confirmation", err)
	}
	f.stage(t)
	source := methodCheckpoint(t, f, 1, 12)
	publishMethodResult(t, f, reportjob.CheckpointName, source)
	f.mm.fail = true
	var child agentcontract.Assignment
	f.e.API = reportWitnessAPI{f.api, func(env conversation.Envelope) error {
		child = testReportAssignment(t, env)
		return witness(child, true)
	}}
	methodThread(t, f)
	if len(f.api.attempts) != 2 || child.ReportJob == nil || child.ReportJob.PreviousInvocationID == nil {
		t.Fatal("registered successor missing")
	}
	if err := witness(child, false); err == nil {
		t.Fatal("ordinary audience confirmation accepted the report witness")
	}
	f.stage(t)
	for _, restart := range []bool{false, true} {
		if restart {
			f.e.currentReport = acceptedReport{}
		}
		if err := witness(child, true); err != nil {
			t.Fatal("durable stage unavailable", restart, err)
		}
	}
	if err := witness(first, true); err == nil {
		t.Fatal("terminal stage still confirmed")
	}
	tampered := child
	tampered.Delivery.Message = strings.Repeat("z", 26)
	if err := tampered.Seal(secret); err != nil {
		t.Fatal(err)
	}
	if err := witness(tampered, true); err == nil {
		t.Fatal("different signed stage received confirmation")
	}
	prior := f.api.attempts[1].Envelope.Report.Prior
	idx := slices.IndexFunc(f.mm.posts, func(p mattermost.Post) bool { return p.ID == prior.Post })
	f.mm.posts[idx].DeleteAt = f.mm.posts[idx].CreateAt + 1
	if err := witness(child, true); err == nil {
		t.Fatal("removed actual checkpoint still confirmed")
	}
	f.mm.posts[idx].DeleteAt = 0
	run := &f.api.snapshot.Sessions[1].Runs[0]
	run.CancelRequested = true
	if err := witness(child, true); err == nil {
		t.Fatal("cancelled active stage still confirmed")
	}
	methodThread(t, f)
	if len(f.api.closures) != 1 || f.api.closures[0].InvocationID != child.InvocationID || f.api.closures[0].Outcome != "cancelled" {
		t.Fatal("explicit cancellation did not close the actual accepted stage")
	}
}

func TestReportAuthorityCancellationSurvivesUncertainSuccessorAndRestart(t *testing.T) {
	for _, retained := range []bool{true, false} {
		t.Run(fmt.Sprint("pending-", retained), func(t *testing.T) {
			f := reportExample(t)
			prev := f.api.attempts[0].Envelope
			source := methodCheckpoint(t, f, 1, 19)
			publishMethodResult(t, f, reportjob.CheckpointName, source)
			s := &f.api.snapshot.Sessions[0]
			parent := s.Runs[0]
			var child conversation.Envelope
			submits := 0
			f.e.API = reportWitnessAPI{f.api, func(env conversation.Envelope) error {
				submits++
				child = env
				a := testReportAssignment(t, env)
				j, err := reportAuthorityJournal(f.card, env.Report)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = j.File.Close() }()
				err = j.Record(t.Context(), reportjob.PublicationEvent{Stage: env.Report.Number, Run: parent.ID, Former: prev.AccessContext.InvocationID.String(), Invocation: a.InvocationID.String(), Digest: a.ReportJob.BindingSHA256, Action: "job-submit", Connector: a.Delivery.Connector, Source: a.Delivery.Source})
				if err != nil {
					t.Fatal(err)
				}
				return context.DeadlineExceeded // Core may have accepted the request.
			}}
			if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("submission was not uncertain", err)
			}
			if submits != 1 || len(f.api.attempts) != 1 || child.Report == nil {
				t.Fatal("unexpected initial submission")
			}
			frozen, present := f.e.get(f.key)
			if !present {
				t.Fatal("uncertain child envelope missing")
			}
			s.Runs[0].CancelRequested = true
			f.api.closeError = context.DeadlineExceeded
			if !retained {
				f.e.clear(f.key)
			}
			if err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("expected uncertain close", err)
			}
			if len(f.api.closures) != 1 || f.api.closures[0].PreviousInvocationID == nil || *f.api.closures[0].PreviousInvocationID != prev.AccessContext.InvocationID || f.api.closures[0].Connector != "mattermost" || f.api.closures[0].Source != f.key.Source || f.api.closures[0].InvocationID != child.AccessContext.InvocationID || f.api.closures[0].Outcome != "cancelled" {
				t.Fatal("wrong close target after uncertain child submission")
			}
			f.e.clear(f.key)
			f.e.closedReport = uuid.Nil
			f.e.currentReport = acceptedReport{}
			known := 1
			if !retained {
				// The same dispatched request becomes visible in Core after the
				// cancellation response was lost. The durable outcome still wins.
				if _, err := f.api.Submit(t.Context(), f.w, child, frozen.Messages, "", "", parent.ID); err != nil {
					t.Fatal(err)
				}
				f.stage(t)
				known++
			}
			f.api.closeError = nil
			methodThread(t, f)
			if len(f.api.closures) != 2 || !reflect.DeepEqual(f.api.closures[0], f.api.closures[1]) || submits != 1 || len(f.api.attempts) != known || f.mm.uploads != 1 {
				t.Fatal("restart changed cancellation or issued another request")
			}
			if err := checkReportWriter(t.Context(), f.card, child.Report, testReportAssignment(t, child)); err == nil {
				t.Fatal("late child can still use closed authority")
			}
		})
	}
}

func TestReportAuthorityCancellingStageCannotReadOrPublish(t *testing.T) {
	f := reportExample(t)
	s, r, token := f.stage(t)
	f.api.snapshot.Sessions[0].Runs[0].Status = "cancelling"
	if code, _ := f.call(t, s.ID, r.ID, token, "method", "", nil); code == http.StatusOK {
		t.Fatal("cancelling stage read the report method")
	}
	if code, _ := f.call(t, s.ID, r.ID, token, "result", reportjob.WorkbookName, methodWorkbook(t)); code == http.StatusOK {
		t.Fatal("cancelling stage published a result")
	}
	if f.mm.uploads != 0 || len(f.api.closures) != 0 {
		t.Fatal("partial cancellation initiated an external action")
	}
}
