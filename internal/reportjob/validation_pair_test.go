package reportjob

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
)

func TestValidationPairJournalRequiresEveryDispatchAndOpeningInOrder(t *testing.T) {
	id := uuid.NewString
	prior := PublicationEvent{Run: id(), Invocation: id()}
	first := PublicationEvent{Run: id(), Invocation: id(), Action: "open", Digest: attachments.Hash([]byte("original assignment"))}
	second := PublicationEvent{Run: id(), Invocation: id(), Action: "open", Digest: attachments.Hash([]byte("diagnostic assignment"))}
	binding := attachments.Hash([]byte("report grant"))
	trail := []PublicationEvent{{Action: "job-submit", Run: prior.Run, Invocation: first.Invocation, Former: prior.Invocation, Digest: binding}, first,
		{Action: "job-submit", Run: first.Run, Invocation: second.Invocation, Former: first.Invocation, Digest: binding}, second}
	link := PublicationEvent{Action: "validation-method-link", Run: second.Run, Former: second.Invocation, Digest: second.Digest,
		FirstRun: first.Run, FirstAssignment: first.Digest, PriorRun: prior.Run, ValidationBinding: binding}
	if !validationOpenings(trail, prior, link) {
		t.Fatal("valid four events did not match")
	}
	for i := range trail {
		if validationOpenings(slices.Delete(slices.Clone(trail), i, i+1), prior, link) {
			t.Fatal("missing entry accepted", i)
		}
		changed := slices.Clone(trail)
		changed[i].Digest = attachments.Hash([]byte("different binding or assignment"))
		if validationOpenings(changed, prior, link) {
			t.Fatal("changed digest accepted", i)
		}
		changed = slices.Clone(trail)
		j := (i + 1) % len(changed)
		changed[i], changed[j] = changed[j], changed[i]
		if validationOpenings(changed, prior, link) {
			t.Fatal("reordered entries accepted", i)
		}
	}
	if validationOpenings(append(slices.Clone(trail), PublicationEvent{Action: "result"}), prior, link) {
		t.Fatal("extra result accepted")
	}
}
