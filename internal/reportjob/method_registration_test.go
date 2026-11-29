package reportjob

import (
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func TestMethodRegistrationDurableBoundary(t *testing.T) {
	path, a := journalFixture(t)
	event := func(stage int) PublicationEvent {
		return PublicationEvent{Stage: stage, Run: uuid.NewString(), Invocation: uuid.NewString(), Digest: strings.Repeat("a", 64), Action: "open"}
	}
	record := func(v PublicationEvent) error { j := testJournal(t, path, a); return j.Record(t.Context(), v) }
	prepare := func(v PublicationEvent) error {
		j := testJournal(t, path, a)
		return j.PrepareMethodLink(t.Context(), v)
	}
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	denied := func(err error) {
		t.Helper()
		if err == nil {
			t.Fatal("unexpected registration or publication")
		}
	}
	count := func() int {
		t.Helper()
		b, err := os.ReadFile(path)
		require(err)
		return strings.Count(string(b), "\n")
	}
	prior, old := event(17), event(18)
	for _, action := range []string{"open", "result", "upload", "publish", "receipt"} {
		prior.Action = action
		require(record(prior))
	}
	require(record(old))
	link := PublicationEvent{Stage: 18, Run: old.Run, Invocation: uuid.NewString(), Action: "method-link", Digest: old.Digest, Former: old.Invocation, PriorRun: prior.Run, PriorSHA: prior.Digest}
	// Existing v3 receivers could record this exact event but rejected
	// every chained method locally. Reopen the real file for each operation.
	require(record(link))
	n := count()
	require(prepare(link))
	wrong := link
	wrong.Invocation = uuid.NewString()
	denied(prepare(wrong))
	wrong = link
	wrong.PriorSHA = strings.Repeat("b", 64)
	denied(prepare(wrong))
	if count() != n {
		t.Fatal("duplicated handover")
	}
	intent := PublicationEvent{Stage: 18, Run: old.Run, Invocation: link.Invocation, Action: "method-submit", Digest: strings.Repeat("d", 64)}
	wrong = intent
	wrong.Run = uuid.NewString()
	denied(record(wrong))
	require(record(intent))
	require(record(intent))
	denied(prepare(link))
	wrong = intent
	wrong.Digest = strings.Repeat("e", 64)
	denied(record(wrong))
	old.Action = "result"
	denied(record(old))
	if count() != n+1 {
		t.Fatal("duplicated dispatch")
	}
	next := event(18)
	next.Invocation = link.Invocation
	require(record(next))
	denied(record(intent))
	denied(prepare(link))
	for _, action := range []string{"result", "upload", "publish", "receipt"} {
		next.Action = action
		require(record(next))
	}
	require(record(event(19)))
}

func TestCheckpointLinkAndOrdinaryAdvanceAreExclusive(t *testing.T) {
	for _, ordering := range []string{"ordinary-first", "replacement-first", "race"} {
		t.Run(ordering, func(t *testing.T) {
			path, a := journalFixture(t)
			record := func(e PublicationEvent) error { j := testJournal(t, path, a); return j.Record(t.Context(), e) }
			link := func(e PublicationEvent) error {
				j := testJournal(t, path, a)
				return j.PrepareMethodLink(t.Context(), e)
			}
			prev := PublicationEvent{Stage: 33, Run: uuid.NewString(), Invocation: uuid.NewString(), Digest: strings.Repeat("a", 64), Action: "open"}
			if err := record(prev); err != nil {
				t.Fatal(err)
			}
			digest := strings.Repeat("c", 64)
			for _, action := range []string{"result", "upload", "publish", "receipt"} {
				x := prev
				x.Action, x.Digest = action, digest
				if err := record(x); err != nil {
					t.Fatal(err)
				}
			}
			v := PublicationEvent{Stage: 34, Run: prev.Run, Invocation: uuid.NewString(), Former: prev.Invocation, Digest: prev.Digest, PriorRun: prev.Run, PriorSHA: digest, Action: "checkpoint-link"}
			for _, bad := range []PublicationEvent{func() PublicationEvent { x := v; x.Digest = strings.Repeat("d", 64); return x }(), func() PublicationEvent { x := v; x.PriorSHA = strings.Repeat("e", 64); return x }()} {
				if link(bad) == nil {
					t.Fatal("unbound certificate")
				}
			}
			normal := v
			normal.Invocation = uuid.NewString()
			normal.Action = "checkpoint-continue"
			var ordinary, upgraded error
			switch ordering {
			case "ordinary-first":
				ordinary = record(normal)
				upgraded = link(v)
			case "replacement-first":
				upgraded = link(v)
				ordinary = record(normal)
			case "race":
				var wg sync.WaitGroup
				wg.Go(func() { ordinary = record(normal) })
				wg.Go(func() { upgraded = link(v) })
				wg.Wait()
			}
			if (ordinary == nil) == (upgraded == nil) {
				t.Fatal("must admit exactly one choice", ordinary, upgraded)
			}
			if upgraded == nil {
				if link(v) != nil {
					t.Fatal("lost pre-HTTP registration")
				}
				intent := PublicationEvent{Stage: v.Stage, Run: v.Run, Invocation: v.Invocation, Digest: strings.Repeat("f", 64), Action: "method-submit"}
				if record(intent) != nil || link(v) == nil || record(normal) == nil {
					t.Fatal("uncertain dispatch admitted another writer")
				}
			} else if record(normal) != nil || link(v) == nil {
				t.Fatal("lost ordinary successor fence")
			}
		})
	}
}

func TestCheckpointRetryFencesLateResult(t *testing.T) {
	for _, order := range []string{"handoff-first", "result-first", "race"} {
		t.Run(order, func(t *testing.T) {
			path, a := journalFixture(t)
			write := func(e PublicationEvent) error { j := testJournal(t, path, a); return j.Record(t.Context(), e) }
			need := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			prior := PublicationEvent{Stage: 31, Run: uuid.NewString(), Invocation: uuid.NewString(), Digest: strings.Repeat("c", 64)}
			for _, action := range []string{"open", "result", "upload", "publish", "receipt"} {
				prior.Action = action
				need(write(prior))
			}
			link := PublicationEvent{Stage: 32, Action: "checkpoint-link", PriorRun: prior.Run, PriorSHA: prior.Digest, Run: prior.Run, Former: prior.Invocation, Invocation: uuid.NewString(), Digest: prior.Digest}
			need(write(link))
			submit := PublicationEvent{Stage: 32, Action: "method-submit", Run: prior.Run, Invocation: link.Invocation, Digest: strings.Repeat("a", 64)}
			need(write(submit))
			writer := PublicationEvent{Stage: 32, Action: "open", Run: uuid.NewString(), Invocation: link.Invocation, Digest: strings.Repeat("f", 64)}
			need(write(writer))
			retry := PublicationEvent{Stage: 32, Action: "checkpoint-retry", PriorRun: prior.Run, PriorSHA: prior.Digest, Run: writer.Run, Former: writer.Invocation, Invocation: uuid.NewString(), Digest: writer.Digest}
			writer.Action = "result"
			var handoff, oldResult error
			switch order {
			case "handoff-first":
				handoff, oldResult = write(retry), write(writer)
			case "result-first":
				oldResult, handoff = write(writer), write(retry)
			default:
				var wg sync.WaitGroup
				wg.Go(func() { handoff = write(retry) })
				wg.Go(func() { oldResult = write(writer) })
				wg.Wait()
			}
			if (handoff == nil) == (oldResult == nil) {
				t.Fatal("ambiguous writer", handoff, oldResult)
			}
			if handoff != nil {
				return
			}
			if write(submit) == nil || write(writer) == nil {
				t.Fatal("former writer remained valid")
			}
			next := submit
			next.Run = writer.Run
			next.Invocation = retry.Invocation
			need(write(next))
			need(write(next))
			next.Digest = strings.Repeat("b", 64)
			if write(next) == nil {
				t.Fatal("changed frozen request")
			}
		})
	}
}
