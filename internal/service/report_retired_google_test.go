package service

import (
	"bytes"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

// First complete the earlier, independently attested interruption. Its child
// publishes the native input of the later interruption under the same job.
func retiredGoogleFixture(t *testing.T) (reportTest, []byte, *reportjob.ServiceStop) {
	t.Helper()
	f, previous, first := serviceStopFixture(t, true)
	methodThread(t, f)
	s, r, token := f.stage(t)
	if code, body := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(body, previous) {
		t.Fatal("previous service recovery did not restore its own input", code)
	}
	archive := methodCheckpoint(t, f, first.Stage, 894)
	publishMethodResult(t, f, reportjob.CheckpointName, archive)
	methodThread(t, f)
	env := f.api.attempts[len(f.api.attempts)-1].Envelope
	stage := env.Report
	a := testReportAssignment(t, env)
	if stage.Attempt != 0 || stage.Diagnostic || stage.Prior.Run != r.ID || stage.Prior.Position != 894 || stage.Prior.SHA != attachments.Hash(archive) {
		t.Fatal("native ordinary stage did not consume the confirmed archive")
	}
	pairJournal(t, f, reportjob.PublicationEvent{Stage: stage.Number, Run: env.Predecessor, Invocation: a.InvocationID.String(),
		Former: a.ReportJob.PreviousInvocationID.String(), Action: "job-submit", Digest: a.ReportJob.BindingSHA256,
		Connector: a.Delivery.Connector, Source: a.Delivery.Source})
	s, r, token = f.stage(t)
	if code, body := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != http.StatusOK || !bytes.Equal(body, archive) {
		t.Fatal("old stage did not open its actual input", code)
	}

	stopped := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1]
	stopped.Services = []string{"kord", "marketing-google"}
	stopped.SandboxState = "deleted"
	oldRun := &stopped.Runs[0]
	failCalculationFixture(oldRun)
	oldRun.Error, oldRun.Phase = "service_credentials_expired", ""
	h := &oldRun.Hooks[0]
	h.Error, h.Completeness, h.Output = oldRun.Error, "unavailable", ""
	denied := oldRun.FinishedAt.Add(-time.Second)
	proof := &reportjob.ServiceStop{Schema: reportjob.RetiredGoogleSchema, Job: f.card.Job, Card: f.card.Digest(), Storage: stage.Storage,
		Session: s.ID, Run: r.ID, Invocation: a.InvocationID.String(), Assignment: a.Confirmation.Digest, Binding: a.ReportJob.BindingSHA256,
		Stage: stage.Number, Prior: *stage.Prior, Method: stage.Method.To, Finished: *oldRun.FinishedAt,
		WorkerPath: "marketing-google/audience", WorkerCode: "audience_unconfirmed", ReceiverCode: "audience_unconfirmed",
		WorkerDenied: denied, ReceiverDenied: denied.Add(-time.Millisecond), Evidence: attachments.Hash([]byte("receiver and worker observations"))}
	previousLoader := loadServiceStop
	loadServiceStop = func(run string) (reportjob.ServiceStop, error) {
		if run == proof.Run {
			return *proof, nil
		}
		return previousLoader(run)
	}
	t.Cleanup(func() { loadServiceStop = previousLoader })
	return f, archive, proof
}

func TestRetiredGoogleRestoresConfirmedInput(t *testing.T) {
	f, archive, proof := retiredGoogleFixture(t)
	before := len(f.api.attempts)
	former := testReportAssignment(t, f.api.attempts[before-1].Envelope)
	links := len(sourceHandoffs(t, f.card))
	methodThread(t, f)
	if len(f.api.attempts) != before+1 || len(sourceHandoffs(t, f.card)) != links+1 {
		t.Fatal("expected one distinct writer transfer")
	}
	candidate := f.api.attempts[before]
	stage := candidate.Envelope.Report
	a := testReportAssignment(t, candidate.Envelope)
	if candidate.Predecessor != proof.Run || stage.Attempt != 1 || !stage.Diagnostic || stage.ServiceStopSHA != proof.Digest() || *stage.Prior != proof.Prior ||
		a.InvocationID == former.InvocationID || a.ReportJob.PreviousInvocationID == nil || *a.ReportJob.PreviousInvocationID != former.InvocationID ||
		a.ReportJob.BindingSHA256 != former.ReportJob.BindingSHA256 || a.ReportJob.JobID != former.ReportJob.JobID ||
		a.Delivery != former.Delivery || a.Author != former.Author || !slices.Equal(a.Readers, former.Readers) || !reflect.DeepEqual(a.ProviderContext, former.ProviderContext) {
		t.Fatal("retry changed the native request, recipient, checkpoint or source grant")
	}
	f.e.clear(f.key)
	methodThread(t, f)
	if len(f.api.attempts) != before+1 || len(sourceHandoffs(t, f.card)) != links+1 {
		t.Fatal("restart duplicated the recovery")
	}
	s, r, token := f.stage(t)
	f.api.decisions = nil
	code, data := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil)
	if code != http.StatusOK || !bytes.Equal(data, archive) || !slices.Equal(f.api.decisions, []string{"restore", "restore"}) {
		t.Fatal("new stage did not verify its input on both sides of the read", code)
	}
	uploads := f.mm.uploads
	publishMethodResult(t, f, reportjob.CheckpointName, methodCheckpoint(t, f, stage.Number, 902))
	methodThread(t, f)
	if len(f.api.attempts) != before+2 || f.mm.uploads != uploads+1 {
		t.Fatal("missing single new native checkpoint")
	}
	next := f.api.attempts[before+1].Envelope
	successor := testReportAssignment(t, next)
	if next.Report.Number != stage.Number+1 || next.Report.Attempt != 0 || next.Report.Diagnostic || next.Report.ServiceStopSHA != "" ||
		next.Report.Prior.Run != r.ID || next.Report.Prior.Position != 902 || successor.ReportJob.PreviousInvocationID == nil ||
		*successor.ReportJob.PreviousInvocationID != a.InvocationID || successor.ReportJob.BindingSHA256 != proof.Binding {
		t.Fatal("subsequent normal stage changed its ancestry")
	}
}

func TestRetiredGoogleHoldsUnconfirmedRecovery(t *testing.T) {
	for _, fault := range []string{"wrong-service", "kord-only-session", "missing-kord", "cancelled", "late-result", "changed-recipients", "other-proof", "revoked-source"} {
		t.Run(fault, func(t *testing.T) {
			f, _, proof := retiredGoogleFixture(t)
			stopped := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1]
			before, uploads := len(f.api.attempts), f.mm.uploads
			links := len(sourceHandoffs(t, f.card))
			switch fault {
			case "wrong-service":
				proof.WorkerPath = "kord/audience"
			case "kord-only-session":
				stopped.Services = []string{"kord"}
			case "missing-kord":
				stopped.Services = []string{"marketing-google"}
			case "cancelled":
				stopped.Runs[0].CancelRequested = true
			case "late-result":
				pairJournal(t, f, reportjob.PublicationEvent{Stage: proof.Stage, Run: proof.Run, Invocation: proof.Invocation,
					Action: "result", Digest: attachments.Hash([]byte("started publication"))})
			case "changed-recipients":
				f.mm.audience = slices.Clone(f.mm.audience[1:])
			case "other-proof":
				proof.Prior.Position++
			case "revoked-source":
				methodThread(t, f)
				if len(f.api.attempts) != before+1 {
					t.Fatal("expected accepted recovery before revocation")
				}
				s, r, token := f.stage(t)
				f.api.decision = func(string) error { return errors.New("assignment revoked") }
				code, body := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil)
				if code == http.StatusOK || bytes.HasPrefix(body, []byte("PK")) {
					t.Fatal("revoked assignment released its input")
				}
				code, _ = f.call(t, s.ID, r.ID, token, "result", reportjob.WorkbookName, methodWorkbook(t))
				if code == http.StatusOK || f.mm.uploads != uploads {
					t.Fatal("revoked assignment released an output")
				}
				return
			}
			_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if len(f.api.attempts) != before || f.mm.uploads != uploads || len(sourceHandoffs(t, f.card)) != links {
				t.Fatal("unconfirmed or conflicting recovery advanced", fault)
			}
		})
	}
}

func TestRetiredGoogleConcurrentSuccessors(t *testing.T) {
	f, _, proof := retiredGoogleFixture(t)
	parent := f.api.attempts[len(f.api.attempts)-1].Envelope
	stopped := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1]
	run := stopped.Runs[0]
	a := testReportAssignment(t, parent)
	digest, err := serviceStopEvidence(t.Context(), f.w, f.card, parent, run, stopped, a)
	if err != nil || digest != proof.Digest() {
		t.Fatal("unexpected proof at concurrent boundary", err)
	}
	before := len(sourceHandoffs(t, f.card))
	ids := [2]string{uuid.NewString(), uuid.NewString()}
	var results [2]error
	start := make(chan struct{})
	var group sync.WaitGroup
	for i := range ids {
		group.Go(func() {
			<-start
			results[i] = transferReportWriter(t.Context(), f.card, parent, run, a, ids[i], "source-handoff")
		})
	}
	close(start)
	group.Wait()
	if (results[0] == nil) == (results[1] == nil) {
		t.Fatal("expected exactly one writer reservation", results)
	}
	winner := ids[0]
	if results[0] != nil {
		winner = ids[1]
	}
	links := sourceHandoffs(t, f.card)
	if len(links) != before+1 || links[before].Invocation != winner || links[before].Former != proof.Invocation || links[before].PriorSHA != proof.Prior.SHA {
		t.Fatal("competing reservations changed the persisted successor")
	}
	j, err := openPublication(f.card)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.File.Close() }()
	if _, err = j.PrepareResult(t.Context(), reportjob.PublicationEvent{Stage: proof.Stage, Run: run.ID, Invocation: a.InvocationID.String(),
		Action: "result", Digest: attachments.Hash([]byte("late old result"))}); err == nil {
		t.Fatal("former writer prepared a new external transfer")
	}
}
