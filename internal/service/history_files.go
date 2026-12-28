package service

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

// Only the original preparation can establish the identity of a lost file.
// Ignore other services' output and reject incomplete or ambiguous results.
func preparedHashes(run conversation.Run, req attachments.Request) []string {
	prefix := "Mattermost input hashes " + attachments.ObjectHash(req) + " "
	var hashes []string
	for _, hook := range run.Hooks {
		if hook.Name != "before_run" || hook.Status != "completed" || hook.Completeness != "complete" {
			continue
		}
		for line := range strings.Lines(hook.Output) {
			if raw, ok := strings.CutPrefix(line, prefix); ok {
				if hashes != nil || json.Unmarshal([]byte(raw), &hashes) != nil || len(hashes) != len(req.Files) {
					return nil
				}
			}
		}
	}
	return hashes
}

// Select verified input references before the first assignment, even when
// reusing a session. A clean retry must confirm the same files again.
// No old credentials, user text, indexes or tool decisions cross the boundary.
func restoreThreadFiles(p *pending, live config.Access, snapshot conversation.Snapshot, posts []mattermost.Post, maxBytes int, original *attachments.Request) {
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
	byID := map[string]mattermost.Post{}
	for _, post := range posts {
		byID[post.ID] = post
	}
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
			if w.RetainsRevision(env.Revision) || w.PreviousFileRevision(env.Revision) || compatible {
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
			if delivered.Delivery != "delivered" || delivered.ExternalKey != key.MessageKey(env.Anchor) {
				continue
			}
			hashes := preparedHashes(run, env.Request)
			for i, file := range env.Request.Files {
				// agentcontract.Assignment.Validate accepts at most 128 attachments.
				// Current inputs take precedence, then the most recent archived files.
				if len(p.Envelope.Request.Files) >= 128 {
					return
				}
				if file.Status != "" {
					continue
				}
				if file.SHA256 == "" && hashes != nil {
					file.SHA256 = hashes[i]
				}
				if !localArtifactPattern.MatchString(file.SHA256) {
					file.SHA256, file.Status = "", "unavailable"
				}
				// Removing the old index frees space on a clean retry. Never
				// spend it on files outside the original signed selection.
				if original != nil && !slices.Contains(original.Files, file) {
					continue
				}
				post, ok := byID[file.PostID]
				if !ok || len(file.Name) > 1024 || seen[file.FileID] || file.Origin != "thread" || file.ChannelID != key.Channel ||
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
