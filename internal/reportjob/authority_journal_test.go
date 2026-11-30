package reportjob

import (
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func TestAuthorityJournalFencesDispatchAndCloseAcrossRestarts(t *testing.T) {
	for _, order := range []string{"dispatch-first", "close-first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			path, storage := journalFixture(t)
			parent, child, parentRun := uuid.NewString(), uuid.NewString(), uuid.NewString()
			binding := strings.Repeat("1", 64)
			base := PublicationEvent{Stage: 8, Run: parentRun, Invocation: parent, Action: "job-cancelled", Digest: binding, Connector: "mattermost", Source: "synthetic"}
			dispatch := PublicationEvent{Stage: 9, Run: parentRun, Invocation: child, Former: parent, Action: "job-submit", Digest: binding, Connector: "mattermost", Source: "synthetic"}
			cancelJournal := testJournal(t, path, storage)
			dispatchJournal := testJournal(t, path, storage)
			var dispatchErr, closeErr error
			var selected PublicationEvent
			send := func() { dispatchErr = dispatchJournal.Record(t.Context(), dispatch) }
			closeJob := func() { selected, closeErr = cancelJournal.CloseAuthority(t.Context(), base) }
			switch order {
			case "dispatch-first":
				send()
				if err := dispatchJournal.Record(t.Context(), dispatch); err != nil {
					t.Fatal(err)
				}
				fork := dispatch
				fork.Invocation = uuid.NewString()
				if dispatchJournal.Record(t.Context(), fork) == nil {
					t.Fatal("second successor admitted")
				}
				wrong := base
				wrong.Invocation = uuid.NewString()
				if _, err := cancelJournal.CloseAuthority(t.Context(), wrong); err == nil {
					t.Fatal("unknown parent closed job")
				}
				closeJob()
			case "close-first":
				closeJob()
				send()
			default:
				var wg sync.WaitGroup
				wg.Go(send)
				wg.Go(closeJob)
				wg.Wait()
			}
			want := parent
			if dispatchErr == nil {
				want = child
			}
			if closeErr != nil || selected.Invocation != want {
				t.Fatal("different winner", selected, dispatchErr, closeErr)
			}
			reopened := testJournal(t, path, storage)
			fixed, err := reopened.AuthorityClose(t.Context())
			if err != nil || fixed != selected {
				t.Fatal("close changed after reopening", err)
			}
			late := base
			late.Action = "job-delivered"
			if got, err := reopened.CloseAuthority(t.Context(), late); err != nil || got != fixed {
				t.Fatal("late candidate rewrote closure", err)
			}
			for _, action := range []string{"open", "result", "upload", "publish"} {
				v := PublicationEvent{Stage: 9, Run: uuid.NewString(), Invocation: child, Action: action, Digest: binding, Connector: "mattermost", Source: "synthetic"}
				if reopened.Record(t.Context(), v) == nil {
					t.Fatal("closed authority accepted external work", action)
				}
			}
		})
	}
}
