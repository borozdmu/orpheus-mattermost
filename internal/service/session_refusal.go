package service

import (
	"encoding/json"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus/agentcontract"
	api "github.com/orpheus-agents/orpheus/client"
)

const lostProtectedSession = "The pending protected request lost its session. Send a new mention."

// A fresh post after idle expiry needs no receipt. Otherwise return only
// the input to reject, leaving independent posts eligible on the next poll.
func reconcileSessionRefusal(snapshot conversation.Snapshot, prior, next *pending, now time.Time) *pending {
	env := &next.Envelope
	key := env.Key()
	invocation := key.Invocation(env.Anchor)
	var record *api.SessionRefusal
	var source *conversation.Session
	ambiguous := false
	for i := range snapshot.Sessions {
		s := &snapshot.Sessions[i]
		if s.SessionRefusals == nil {
			continue
		}
		for j := range *s.SessionRefusals {
			r := &(*s.SessionRefusals)[j]
			if r.InvocationID != invocation && !slices.Contains(env.TriggerIDs, r.Anchor) &&
				r.RequestKey.String() != key.Operation(env.Anchor, "run", s.ID, next.Predecessor) &&
				!slices.ContainsFunc(r.Versions, func(v api.RefusedVersion) bool { return slices.Contains(env.TriggerIDs, v.ID) }) {
				continue
			}
			if record != nil {
				ambiguous = true
				continue
			}
			source, record = s, r
		}
	}
	if record == nil && prior == nil {
		return nil
	}
	if record != nil && !ambiguous && source == &snapshot.Sessions[len(snapshot.Sessions)-1] &&
		next.bindSessionRefusal(source, record, prior, now) {
		return nil
	}
	if prior != nil && !slices.Equal(prior.Envelope.TriggerIDs, env.TriggerIDs) {
		return prior
	}
	// A later post can join the same batch after a restart. The refusal
	// receipt must cover just the matching posts at their current versions.
	if prior == nil && len(env.TriggerIDs) > 1 {
		covered := slices.DeleteFunc(slices.Clone(env.TriggerIDs), func(id string) bool {
			return id != record.Anchor && !slices.ContainsFunc(record.Versions, func(v api.RefusedVersion) bool { return v.ID == id })
		})
		if len(covered) != 0 {
			env.Anchor, env.TriggerIDs = covered[0], covered
		}
	}
	return next
}

func (next *pending) bindSessionRefusal(source *conversation.Session, r *api.SessionRefusal, prior *pending, now time.Time) bool {
	env := &next.Envelope
	key := env.Key()
	invocation := key.Invocation(env.Anchor)
	w := next.Workflow
	last := source.Latest()
	sid, err := uuid.Parse(source.ID)
	if err != nil || sid == uuid.Nil ||
		!source.AllowMultipleRuns || !source.SandboxUnavailable() || source.ExternalKey != key.External() ||
		last == nil || last.SessionID != source.ID || last.ID != next.Predecessor || last.Status != "completed" || last.CancelRequested ||
		r.Consumed || r.Predecessor == uuid.Nil || r.Predecessor.String() != last.ID || r.InvocationID != invocation ||
		r.RequestKey.String() != key.Operation(env.Anchor, "run", source.ID, last.ID) || r.Revision != env.Revision || env.Revision != w.EffectiveRevision ||
		!r.ExpiresAt.After(now) || r.ObservedAt.IsZero() || r.ObservedAt.After(now) ||
		!w.ParticipantRouting || w.Access == nil || w.AgentID == "" || next.Run != "" || next.Session != "" || env.Report != nil || env.FileScripts != nil ||
		env.AccessContext == nil || env.AccessContext.Assignment == nil || env.AccessContext.InvocationID != invocation ||
		len(env.TriggerIDs) == 0 || len(r.Versions) != len(env.TriggerIDs) || r.Anchor != env.Anchor || env.TriggerIDs[0] != r.Anchor ||
		r.InputHash != attachments.Hash([]byte(joinedInput(next.Messages))) {
		return false
	}
	for i, v := range r.Versions {
		if v.ID != env.TriggerIDs[i] || !slices.Contains(env.Versions, conversation.Version{ID: v.ID, EditedAt: v.EditAt, Hash: v.Sha256}) {
			return false
		}
	}
	if prior != nil && (prior.Session != source.ID || prior.Predecessor != last.ID || prior.Workflow.Profile != w.Profile ||
		!slices.Equal(prior.Envelope.TriggerIDs, env.TriggerIDs) || !slices.Equal(prior.Envelope.Versions, env.Versions) ||
		!slices.Equal(prior.Envelope.Request.Files, env.Request.Files) || !sameSubmission(*prior, *next) ||
		!prior.Envelope.AccessContext.ContextObservedAt.Equal(r.ObservedAt)) {
		return false
	}

	// Reconstruct from the freshly authorized input. The original observation
	// belongs to the immutable assignment and must never extend its lifetime.
	task, err := agentcontract.Decode(*env.AccessContext.Assignment)
	if err != nil || !task.ContinuousRun || !task.RetainsPermissions() || task.ReportJob != nil {
		return false
	}
	task.Confirmation.ObservedAt = r.ObservedAt
	secret := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
	if task.Digest() != r.AssignmentDigest || task.Seal(secret) != nil || task.Verify(secret, now) != nil {
		return false
	}
	raw, err := json.Marshal(task)
	if err != nil {
		return false
	}
	env.AccessContext.ContextObservedAt = r.ObservedAt
	env.AccessContext.Assignment = new(json.RawMessage(raw))
	env.SessionRefusal = &api.SessionRefusalRef{SessionID: sid, RequestKey: r.RequestKey}
	next.refusalExpires = r.ExpiresAt
	return true
}
