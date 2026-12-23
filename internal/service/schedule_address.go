package service

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
)

type scheduleAddress struct {
	root, mode, readerDigest string
}

// Use the sorted numeric identities from the authenticated assignment. A
// changing membership affects a future occurrence, not this registration.
func readerHash(raw json.RawMessage) string {
	var ids []int64
	if json.Unmarshal(raw, &ids) != nil || len(ids) == 0 {
		return ""
	}
	slices.Sort(ids)
	if ids[0] <= 0 {
		return ""
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return ""
	}
	return scheduleFingerprint(encoded)
}

// The caller cannot supply a thread. Runtime already owns the active thread
// keys, including the slot reserved while Core is committing a submission.
// Keep no copy of a conversation or assignment outside normal reconciliation.
func (r *Runtime) confirmScheduleAddress(ctx context.Context, q scheduleAddressRequest) (scheduleAddress, error) {
	var address scheduleAddress
	r.mu.Lock()
	var keys []conversation.Key
	for k, n := range r.active {
		if n > 0 && k.Source == q.Source && k.Channel == q.Chat && config.ValidID(k.Root) {
			keys = append(keys, k)
		}
	}
	epoch := r.epoch
	r.mu.Unlock()

	var found conversation.Key
	var sid, rid string
	for _, k := range keys {
		snapshot, err := r.Engine.API.Snapshot(ctx, k)
		if err != nil {
			return scheduleAddress{}, errScheduleUnconfirmed
		}
		for _, session := range snapshot.Sessions {
			run := session.Latest()
			if run == nil || !scheduleRunActive(*run) || run.SessionID != session.ID || session.ExternalKey != k.External() {
				continue
			}
			env, msg, err := initialInput(session, *run)
			if err != nil || env.AccessContext == nil || env.AccessContext.InvocationID.String() != q.InvocationID {
				continue
			}
			if rid != "" || msg.Delivery != "delivered" || msg.ExternalKey != k.MessageKey(env.Anchor) ||
				env.AccessProof == nil || env.AccessProof.Audience == nil {
				return scheduleAddress{}, errScheduleUnconfirmed
			}
			w, err := r.Engine.corporateRoute(k.Channel, env.AccessProof.Audience.ChannelType)
			if err != nil || !w.ParticipantRouting || w.Draining {
				return scheduleAddress{}, errScheduleUnconfirmed
			}
			a, err := r.Engine.participantAssignment(*w, k, env)
			if err != nil || a.Confirmation.Digest != q.AssignmentDigest || a.Agent != q.Agent ||
				a.Author.Namespace != q.ActorNamespace || a.Author.ID != q.ActorID || a.Author.PrincipalID != q.ActorPrincipalID {
				return scheduleAddress{}, errScheduleUnconfirmed
			}
			address = scheduleAddress{root: k.Root, mode: "group", readerDigest: readerHash(a.ProviderContext[w.Access.IdentityProjection.AudienceField])}
			if a.Audience.ChannelType == "D" {
				if len(a.Readers) != 1 || a.Readers[0] != a.Author {
					return scheduleAddress{}, errScheduleUnconfirmed
				}
				address.mode = "direct"
			}
			if address.readerDigest == "" || a.Author.BotID != "" || a.Audience.ChannelType != env.AccessProof.Audience.ChannelType {
				return scheduleAddress{}, errScheduleUnconfirmed
			}
			found, sid, rid = k, session.ID, run.ID
		}
	}
	if sid == "" || rid == "" {
		return scheduleAddress{}, errScheduleUnconfirmed
	}
	live, err := r.Engine.API.Run(ctx, sid, rid)
	if err != nil || live.ID != rid || live.SessionID != sid || !scheduleRunActive(live) {
		return scheduleAddress{}, errScheduleUnconfirmed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.epoch != epoch || r.active[found] == 0 {
		return scheduleAddress{}, errScheduleUnconfirmed
	}
	return address, nil
}

func scheduleRunActive(run conversation.Run) bool {
	return liveReportRun(run) && run.FinishedAt == nil && (run.DeadlineAt == nil || time.Now().Before(*run.DeadlineAt))
}
