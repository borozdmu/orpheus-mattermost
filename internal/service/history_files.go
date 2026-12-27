package service

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

// A clean retry has no transcript plan. It must still prove every old file.
func (e *Engine) prepareHistory(p *pending, latest *conversation.Session, live config.Access, snapshot conversation.Snapshot, posts []mattermost.Post, original *attachments.Request) {
	env, w := p.Envelope, p.Workflow
	if w.Access == nil || p.Run != "" || env.Report != nil || !w.ParticipantRouting || w.Access.ConnectorInput ||
		w.Access.LocalPolicy() || len(snapshot.Sessions) == 0 || w.HistoryFilePolicy == nil && (latest == nil || latest.SandboxState != "deleted") {
		return
	}
	current, ok := e.historyAssignment(*p)
	if !ok {
		return
	}
	gate := recoveryPlan{
		Conversation: env.Key().External(), Anchor: env.Anchor, Author: current.Author.ID,
		Source: env.Source, ChannelType: p.Channel.Type, Team: p.Channel.TeamID,
		Count: len(env.AccessProof.AudienceSubjects), Members: attachments.ObjectHash(env.AccessProof.AudienceSubjects),
		Observed: current.Confirmation.ObservedAt.UnixMilli(),
	}
	p.Envelope.RecoveryPlan = e.recoveryPlan(*p, latest, posts, current, gate)
	if w.HistoryFilePolicy == nil || live.ConnectorInput || live.LocalPolicy() {
		return
	}
	key := env.Key()
	byID := map[string]mattermost.Post{}
	for _, post := range posts {
		if _, dup := byID[post.ID]; dup {
			return
		}
		byID[post.ID] = post
	}
	anchor, ok := byID[env.Anchor]
	if !ok || !validRecoveryPost(anchor, key, current.Author.ID) || !slices.Contains(env.Versions, conversation.PostVersion(anchor)) {
		return
	}

	// Each source has to match the fresh assignment, even without a transcript.
	allowed := func(old conversation.Envelope) bool {
		if old.Kind != "initial" || old.LocalFiles || old.ConnectorInput || !reflect.DeepEqual(old.AccessProof, env.AccessProof) {
			return false
		}
		prior, err := e.signedThreadInput(w, key, old)
		return err == nil && signedHistoryChannel(prior, p.Channel) && recoveryFilesBound(old, prior.Attachments) &&
			prior.Author == current.Author && slices.Equal(prior.Readers, current.Readers) &&
			reflect.DeepEqual(prior.ProviderContext, current.ProviderContext) &&
			prior.InvocationID != current.InvocationID && !prior.Confirmation.ObservedAt.After(current.Confirmation.ObservedAt)
	}
	start := len(env.Request.Files)
	selectThreadFiles(p, live, snapshot, byID, e.Config.MaxRequestBytes, original, allowed)
	files := p.Envelope.Request.Files[start:]
	if len(files) == 0 {
		return
	}
	// Pass only references from this observation. Missing or oversized hook
	// data never turns an archived file into an ordinary input.
	gate.Current = []recoveryPost{recoveryReference(anchor)}
	seen := map[string]bool{}
	for _, f := range files {
		if !seen[f.PostID] {
			gate.Current = append(gate.Current, recoveryReference(byID[f.PostID]))
			seen[f.PostID] = true
		}
	}
	raw, _ := json.Marshal(gate)
	p.Envelope.HistoryFiles = string(raw)
}

// Select verified input references before the first assignment, even when
// reusing a session. A clean retry must confirm the same files again.
// No old credentials, user text, indexes or tool decisions cross the boundary.
func selectThreadFiles(p *pending, live config.Access, snapshot conversation.Snapshot, byID map[string]mattermost.Post, maxBytes int, original *attachments.Request, allowed func(conversation.Envelope) bool) {
	w := p.Workflow
	history := w.HistoryFilePolicy
	proof := p.Envelope.AccessProof
	key := p.Envelope.Key()
	if history == nil || !w.ParticipantRouting || !live.VerifyAccountCards || live.LocalPolicy() || live.ConnectorInput ||
		w.ID != key.Workflow || w.AgentID == "" ||
		live.ScopeContext["agent_id"] != w.AgentID || len(live.IdentityProjection.Subjects) == 0 ||
		proof == nil || proof.Audience == nil ||
		len(proof.AudienceSubjects) < 2 || !slices.Contains(proof.AudienceSubjects, live.BotID) || proof.Audience.ChannelID != key.Channel || !proof.Audience.Complete || p.Run != "" || p.Envelope.Report != nil {
		return
	}
	current := proof.Audience
	switch current.ChannelType {
	case "P":
		if current.Kind != "exact" {
			return
		}
	case "D", "G":
		if !protectedChannelType(w, current.ChannelType) || current.Kind != "exact" || current.Validate() != nil {
			return
		}
	case "O":
		if !w.PublicTeamAudience || current.Kind != "team-current" || current.Validate() != nil || len(current.Groups) != 1 || current.Groups[0].Instance != current.Instance {
			return
		}
	default:
		return
	}
	// Rebuild the old digest solely from identities confirmed on this turn.
	// Only the historical check uses the retired policy.
	old := live
	old.ScopeContext = maps.Clone(live.ScopeContext)
	old.ScopeContext["policy_space_id"] = history.PolicySpace
	old.VerifyAccountCards = history.VerifiedCards
	digest, err := old.Digest()
	if err != nil {
		return
	}
	previous := w
	previous.Access = &old
	seen := map[string]bool{}
	for _, f := range p.Envelope.Request.Files {
		seen[f.FileID] = true
	}
	for _, session := range slices.Backward(snapshot.Sessions) {
		if session.ExternalKey != key.External() || session.LocalFiles || len(session.Services) == 0 {
			continue
		}
		for _, run := range slices.Backward(session.Runs) {
			if !run.Terminal() || run.SessionID != session.ID {
				continue
			}
			env, delivered, readErr := initialInput(session, run)
			if readErr != nil || env.Report != nil || env.AccessProof == nil ||
				env.WindowEnd <= 0 ||
				len(env.Request.Files) == 0 || env.Request.Validate() != nil || env.Request.SourceID != key.Source ||
				env.Request.BotID != live.BotID || env.Request.RootID != key.Root || env.Request.ChannelID != key.Channel ||
				env.Request.AnchorID != env.Anchor {
				continue
			}
			// Imported files need the retired policy. For subsequent runs
			// under this workflow, verify the original receipt under the live
			// policy and require all current recipients to be covered.
			source := previous
			_, _, compatible := w.SkillSource(session.SandboxTemplate, session.Revision, env.Revision)
			// Only the fully verified deleted predecessor may use the prior
			// hook digest. The current policy and all per-file checks still apply.
			recovered := p.Envelope.RecoveryPlan != "" && session.SandboxState == "deleted" &&
				session.Latest() != nil && session.Latest().ID == p.Predecessor && w.RecoveryRevision(env.Revision)
			if w.RetainsRevision(env.Revision) || w.PreviousFileRevision(env.Revision) || compatible || recovered {
				original := env.AccessProof.Audience
				if original == nil || original.Kind != current.Kind || original.ChannelType != current.ChannelType || original.ChannelID != key.Channel || !original.Complete ||
					original.Instance != current.Instance ||
					current.ChannelType != "P" && original.Validate() != nil ||
					current.ChannelType == "O" && (len(original.Groups) != 1 || original.Groups[0].Instance != current.Instance || original.Groups[0].TeamID != current.Groups[0].TeamID) ||
					slices.ContainsFunc(proof.AudienceSubjects, func(id string) bool { return !slices.Contains(env.AccessProof.AudienceSubjects, id) }) {
					continue
				}
				source = w
			} else if current.ChannelType != "P" || !slices.Contains(w.HistoryNamespaces, key.Workflow) || env.WindowEnd >= w.Since.UnixMilli() || env.AccessProof.ProjectionDigest != digest ||
				!slices.Equal(env.AccessProof.AudienceSubjects, proof.AudienceSubjects) {
				continue
			}
			if _, err := protectedContract(&session, &run, source, key); err != nil {
				continue
			}
			if delivered.Delivery != "delivered" || delivered.Error != "" || delivered.ExternalKey != key.MessageKey(env.Anchor) || !allowed(env) {
				continue
			}
			for _, file := range env.Request.Files {
				// agentcontract.Assignment.Validate accepts at most 128 attachments.
				// Current inputs take precedence, then the most recent archived files.
				if len(p.Envelope.Request.Files) >= 128 {
					return
				}
				post, ok := byID[file.PostID]
				if !ok || len(file.Name) > 1024 || seen[file.FileID] || file.Origin != "thread" || file.Status != "" || file.ChannelID != key.Channel ||
					!validRecoveryPost(post, key, env.AccessContext.Subject.ID) || slices.Contains(p.Envelope.TriggerIDs, post.ID) ||
					!slices.Contains(post.FileIDs, file.FileID) || !slices.Contains(env.TriggerIDs, post.ID) ||
					!slices.Contains(env.Versions, conversation.PostVersion(post)) {
					continue
				}
				file.Origin = "thread_history"
				// A clean retry can only reduce the original selection.
				if original != nil && !slices.Contains(original.Files, file) {
					continue
				}
				candidate := p.Envelope
				candidate.Request.Files = append(candidate.Request.Files, file)
				if fits, err := conversation.FitsInput(p.Messages, candidate, maxBytes); err != nil || !fits {
					continue
				}
				p.Envelope = candidate
				seen[file.FileID] = true
			}
		}
	}
}
