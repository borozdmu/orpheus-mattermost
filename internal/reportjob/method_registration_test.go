package reportjob

import (
	"os"
	"strings"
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
