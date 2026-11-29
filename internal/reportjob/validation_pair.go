package reportjob

// A validated method replacement consumes exactly two writers, both dispatched
// from this ledger. A late result, even before upload, invalidates the boundary.
func validationOpenings(history []PublicationEvent, prior, link PublicationEvent) bool {
	if len(history) != 4 || !GUID(link.FirstRun) || !sha.MatchString(link.FirstAssignment) ||
		link.FirstRun == link.Run || link.PriorRun == link.FirstRun || link.PriorRun == link.Run {
		return false
	}
	firstSubmit, first, replaySubmit, replay := history[0], history[1], history[2], history[3]
	return sha.MatchString(link.ValidationBinding) && firstSubmit.Digest == link.ValidationBinding && replaySubmit.Digest == link.ValidationBinding &&
		firstSubmit.Action == "job-submit" && first.Action == "open" &&
		replaySubmit.Action == "job-submit" && replay.Action == "open" &&
		firstSubmit.Run == prior.Run && firstSubmit.Former == prior.Invocation &&
		firstSubmit.Invocation == first.Invocation && first.Run == link.FirstRun && first.Digest == link.FirstAssignment &&
		replaySubmit.Run == first.Run && replaySubmit.Former == first.Invocation &&
		replaySubmit.Invocation == replay.Invocation && replay.Run == link.Run &&
		replay.Invocation == link.Former && replay.Digest == link.Digest
}
