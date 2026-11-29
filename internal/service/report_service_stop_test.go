package service

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

func serviceStopFixture(t *testing.T, recordDispatch bool) (reportTest, []byte, *reportjob.ServiceStop) {
	t.Helper()
	f, method, _ := pairFixture(t, false)
	methodThread(t, f)
	s, r, token := f.stage(t)
	if status, _ := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); status != 200 {
		t.Fatal("cannot open original method", status)
	}
	cp := methodCheckpoint(t, f, method.Stage, 678)
	publishMethodResult(t, f, reportjob.CheckpointName, cp)
	methodThread(t, f)
	p := f.api.attempts[len(f.api.attempts)-1]
	grant := testReportAssignment(t, p.Envelope)
	stage := p.Envelope.Report
	if stage.Number != method.Stage+1 || stage.Prior.Position != 678 || grant.ReportJob.PreviousInvocationID == nil {
		t.Fatal("ordinary registered successor missing")
	}
	if recordDispatch {
		pairJournal(t, f, reportjob.PublicationEvent{Action: "job-submit", Stage: stage.Number, Run: p.Predecessor, Invocation: grant.InvocationID.String(),
			Former: grant.ReportJob.PreviousInvocationID.String(), Digest: grant.ReportJob.BindingSHA256, Connector: grant.Delivery.Connector, Source: grant.Delivery.Source})
	}
	s, r, token = f.stage(t)
	if status, b := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); status != 200 || !bytes.Equal(cp, b) {
		t.Fatal("different previous archive", status)
	}
	ss := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1]
	ss.SandboxState = "deleted"
	stop := &ss.Runs[0]
	failCalculationFixture(stop)
	stop.Error, stop.Phase = "service_credentials_expired", ""
	h := &stop.Hooks[0]
	h.Error, h.Output, h.Completeness = stop.Error, "", "unavailable"
	when := stop.FinishedAt.Add(-time.Second)
	proof := &reportjob.ServiceStop{Schema: "orpheus.mattermost.report-service-stop.v1", Job: f.card.Job, Card: f.card.Digest(), Storage: stage.Storage, Session: ss.ID, Run: stop.ID,
		Invocation: grant.InvocationID.String(), Assignment: grant.Confirmation.Digest, Binding: grant.ReportJob.BindingSHA256, Method: method.To, Stage: stage.Number, Prior: *stage.Prior,
		WorkerPath: "marketing-google/audience", WorkerCode: "audience_unconfirmed", ReceiverCode: "audience_unconfirmed", Evidence: attachments.Hash([]byte("correlated native observations")),
		Finished: *stop.FinishedAt, DirectoryDown: when.Add(-13 * time.Second), IngressDown: when.Add(-14 * time.Second),
		DirectoryUp: when.Add(20 * time.Second), IngressUp: when.Add(24 * time.Second), WorkerDenied: when, ReceiverDenied: when.Add(-time.Millisecond)}
	old := loadServiceStop
	loadServiceStop = func(run string) (reportjob.ServiceStop, error) {
		if run != proof.Run {
			return reportjob.ServiceStop{}, os.ErrNotExist
		}
		return *proof, nil
	}
	t.Cleanup(func() { loadServiceStop = old })
	return f, cp, proof
}

func TestConfirmedServiceStop(t *testing.T) {
	for _, fault := range []string{"success", "no-attestation", "no-dispatch", "changed-method-bytes", "other-issuer", "directory-running", "other-assignment", "wrong-archive", "other-revision", "google-removed", "kord-removed", "roster-changed", "directory-unavailable", "cancelled", "still-running", "hook-output", "expired-deadline", "pending-result", "uncertain-child", "before-http", "unknown-http"} {
		t.Run(fault, func(t *testing.T) {
			f, archive, proof := serviceStopFixture(t, fault != "no-dispatch")
			prev := f.api.attempts[len(f.api.attempts)-1].Envelope
			stopped := &f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1]
			old := &stopped.Runs[0]
			switch fault {
			case "changed-method-bytes":
				f.mm.data[prev.Report.Method.File] = []byte("unapproved")
			case "no-attestation":
				proof.Run = uuid.NewString()
			case "other-issuer":
				proof.WorkerPath = "kord/audience"
			case "directory-running":
				proof.DirectoryUp = proof.ReceiverDenied
			case "other-assignment":
				proof.Assignment = proof.Method
			case "wrong-archive":
				proof.Prior.SHA = proof.Binding
			case "other-revision":
				proof.Method = proof.Binding
			case "google-removed":
				f.w.Services = []string{"kord"}
			case "kord-removed":
				f.w.Services = []string{"marketing-google"}
			case "directory-unavailable":
				t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_TOKEN", "")
			case "roster-changed":
				f.mm.audience = slices.Delete(slices.Clone(f.mm.audience), 0, 1)
			case "cancelled":
				old.CancelRequested = true
			case "still-running":
				stopped.SandboxState = "running"
			case "hook-output":
				old.Hooks[0].Output = "ambiguous"
			case "expired-deadline":
				old.Hooks[0].DeadlineAt = old.Hooks[0].FinishedAt
			case "pending-result":
				pairJournal(t, f, reportjob.PublicationEvent{Stage: prev.Report.Number, Run: old.ID, Invocation: proof.Invocation, Action: "result", Digest: proof.Method})
			case "uncertain-child":
				grant := testReportAssignment(t, prev)
				pairJournal(t, f, reportjob.PublicationEvent{Stage: prev.Report.Number, Run: old.ID, Invocation: uuid.NewString(), Former: proof.Invocation, Action: "job-submit",
					Digest: proof.Binding, Source: grant.Delivery.Source, Connector: grant.Delivery.Connector})
			case "before-http", "unknown-http":
				f.api.failure = errors.New("interrupted registration")
			}
			n := len(f.api.attempts)
			err := f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
			if fault != "success" && fault != "before-http" && fault != "unknown-http" {
				if len(f.api.attempts) != n || len(sourceHandoffs(t, f.card)) != 0 {
					t.Fatal("unexpected retry", fault, err)
				}
				return
			}
			if len(f.api.attempts) != n+1 {
				t.Fatal("no retry", err)
			}
			p := f.api.attempts[n]
			child := testReportAssignment(t, p.Envelope)
			if child.InvocationID.String() == proof.Invocation || child.ReportJob.PreviousInvocationID.String() != proof.Invocation || child.ReportJob.BindingSHA256 != proof.Binding ||
				p.Envelope.Report.ServiceStopSHA != proof.Digest() || !p.Envelope.Report.Diagnostic || p.Envelope.Report.Attempt != 1 || p.Predecessor != old.ID ||
				*p.Envelope.Report.Prior != proof.Prior || !p.Envelope.Report.Method.Match(*prev.Report.Method) {
				t.Fatal("new assignment or prior changed")
			}
			links := sourceHandoffs(t, f.card)
			if len(links) != 1 || links[0].Former != proof.Invocation || links[0].Invocation != child.InvocationID.String() {
				t.Fatal("unexpected handoff")
			}
			if fault == "before-http" || fault == "unknown-http" {
				if err == nil {
					t.Fatal("missing injected failure")
				}
				if fault == "unknown-http" {
					pairJournal(t, f, reportjob.PublicationEvent{Stage: proof.Stage, Run: proof.Run, Invocation: child.InvocationID.String(), Action: "method-submit", Digest: attachments.Hash([]byte("signed request"))})
				}
				f.api.failure = nil
				f.e.clear(f.key)
				_ = f.e.Thread(t.Context(), f.w, f.key, f.mm.channel, true)
				want := n + 2
				if fault == "unknown-http" {
					want = n + 1
				}
				if len(f.api.attempts) != want || !slices.Equal(links, sourceHandoffs(t, f.card)) || f.api.attempts[want-1].Envelope.AccessContext.InvocationID != child.InvocationID {
					t.Fatal("restarted an uncertain writer or lost its identity")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			s, r, token := f.stage(t)
			f.api.decisions = nil
			if code, b := f.call(t, s.ID, r.ID, token, "checkpoint", "", nil); code != 200 || !bytes.Equal(b, archive) || !slices.Equal(f.api.decisions, []string{"restore", "restore"}) {
				t.Fatal("retry did not restore the confirmed archive under fresh authorization", code)
			}
			publishMethodResult(t, f, reportjob.CheckpointName, methodCheckpoint(t, f, proof.Stage, 679))
			methodThread(t, f)
			next := f.api.attempts[len(f.api.attempts)-1].Envelope
			if next.Report.Number != proof.Stage+1 || next.Report.Attempt != 0 || next.Report.Diagnostic || next.Report.Prior.Run != r.ID || next.Report.Prior.Position != 679 || next.Report.ServiceStopSHA != "" {
				t.Fatal("missing ordinary successor")
			}
		})
	}
}
