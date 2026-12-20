package service

import (
	"maps"
	"slices"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

// Recover only the input file references of delivered triggers. The new
// sandbox fetches them through the normal Mattermost attachment checks.
// No old credentials, user text, indexes or tool decisions cross the boundary.
func restoreThreadFiles(p *pending, live config.Access, snapshot conversation.Snapshot, posts []mattermost.Post, maxBytes int) {
	w := p.Workflow
	history := w.HistoryFilePolicy
	proof := p.Envelope.AccessProof
	key := p.Envelope.Key()
	if history == nil || !w.ParticipantRouting || !live.VerifyAccountCards || live.LocalPolicy() || live.ConnectorInput ||
		!slices.Contains(w.HistoryNamespaces, key.Workflow) || w.ID != key.Workflow || w.AgentID == "" ||
		live.ScopeContext["agent_id"] != w.AgentID || len(live.IdentityProjection.Subjects) == 0 ||
		proof == nil || proof.Audience == nil || proof.Audience.Kind != "exact" || proof.Audience.ChannelType != "P" ||
		proof.Audience.ChannelID != key.Channel || !proof.Audience.Complete || p.Session != "" || p.Run != "" || p.Envelope.Report != nil {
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
	byID := map[string]mattermost.Post{}
	for _, post := range posts {
		byID[post.ID] = post
	}
	seen := map[string]bool{}
	for _, f := range p.Envelope.Request.Files {
		seen[f.FileID] = true
	}
	for _, session := range slices.Backward(snapshot.Sessions) {
		if session.ExternalKey != key.External() || session.LocalFiles || len(session.Services) == 0 ||
			slices.ContainsFunc(session.Services, func(s string) bool { return !slices.Contains(w.Services, s) }) {
			continue
		}
		for _, run := range slices.Backward(session.Runs) {
			if !run.Terminal() || run.SessionID != session.ID {
				continue
			}
			env, delivered, readErr := initialInput(session, run)
			if readErr != nil || env.Report != nil || env.AccessProof == nil || env.AccessProof.ProjectionDigest != digest ||
				!slices.Equal(env.AccessProof.AudienceSubjects, proof.AudienceSubjects) ||
				env.WindowEnd <= 0 || env.WindowEnd >= w.Since.UnixMilli() || env.Revision == w.EffectiveRevision ||
				len(env.Request.Files) == 0 || env.Request.Validate() != nil || env.Request.SourceID != key.Source ||
				env.Request.BotID != live.BotID || env.Request.RootID != key.Root || env.Request.ChannelID != key.Channel ||
				env.Request.AnchorID != env.Anchor {
				continue
			}
			if _, err := protectedContract(&session, &run, previous, key); err != nil {
				continue
			}
			if delivered.Delivery != "delivered" || delivered.ExternalKey != key.MessageKey(env.Anchor) {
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
					post.ChannelID != key.Channel || post.Root() != key.Root || post.DeleteAt != 0 || post.UserID != env.AccessContext.Subject.ID ||
					!slices.Contains(post.FileIDs, file.FileID) || !slices.Contains(env.TriggerIDs, post.ID) ||
					!slices.Contains(env.Versions, conversation.PostVersion(post)) {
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
