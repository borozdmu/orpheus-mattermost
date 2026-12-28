package service

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/sandbox"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

// This operation is internal to the existing authenticated Core connection.
// The caller cannot select a post, a file, an old invocation or a workspace.
func withPublishedDraft(next http.Handler, engine func(string) *Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Orpheus-Witness") != "published-draft.v1" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		secret := os.Getenv("ORPHEUS_AUDIENCE_SECRET")
		if r.Method != "POST" || len(secret) < 32 || !hmac.Equal([]byte(r.Header.Get("Authorization")), []byte("Bearer "+secret)) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), audienceReadBudget)
		defer cancel()
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		a, err := agentcontract.Decode(raw)
		if err != nil || a.Verify(secret, time.Now()) != nil || a.Agent != "devkord" || !a.ContinuousRun || a.ReportJob != nil || a.ScheduledText != nil ||
			a.Delivery.Connector != "mattermost" || a.Audience.ChannelType != "P" || a.Audience.Kind != "exact" || !a.Audience.Complete {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		e := engine(a.Delivery.Source)
		sid, rid := r.Header.Get("X-Orpheus-Session"), r.Header.Get("X-Orpheus-Run")
		if e == nil || uuid.Validate(sid) != nil || uuid.Validate(rid) != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		source, ok := e.MM.(attachments.InputSource)
		if !ok {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		response := map[string]any{"session": sid, "run": rid, "invocation": a.InvocationID.String(), "assignment": a.Confirmation.Digest}
		initial := e.replacement(ctx, a, sid, rid)
		if initial == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// One authenticated request, two independent results. Never infer
		// access to an input from the presence of a published output.
		var prior *priorSelection
		if initial.resume && r.Header.Get("X-Orpheus-Continuation") == "thread.v1" {
			prior = e.selectPrior(ctx, a, initial)
			if prior != nil {
				prior.readInputs(ctx, source)
			}
		}
		input, found := e.publishedDraft(ctx, a, initial)
		var original []byte
		if found {
			original, err = source.Download(ctx, input.FileID, input.Size)
			found = err == nil && int64(len(original)) == input.Size && attachments.Hash(original) == input.SHA256
		}
		if (!found && prior == nil) || ctx.Err() != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		current := e.replacement(ctx, a, sid, rid)
		if current == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if found {
			if verified, ok := e.publishedDraft(ctx, a, current); ok && verified == input {
				response["name"], response["sha256"], response["size"], response["data"] = input.Name, input.SHA256, input.Size, original
			}
		}
		if prior != nil && current.resume {
			if check := e.selectPrior(ctx, a, current); check != nil && prior.binding == check.binding {
				response["continuation"] = prior.selection
			}
		}
		if response["data"] == nil && response["continuation"] == nil || ctx.Err() != nil || a.Verify(secret, time.Now()) != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	})
}

type replacementSession struct {
	w      *config.Workflow
	key    conversation.Key
	snap   conversation.Snapshot
	latest conversation.Session
	resume bool
}

func (e *Engine) replacement(ctx context.Context, a agentcontract.Assignment, sid, rid string) *replacementSession {
	if ctx.Err() != nil || a.Delivery.Source != e.SourceID || a.Delivery.Chat != a.Audience.ChannelID {
		return nil
	}
	w, err := e.corporateRoute(a.Delivery.Chat, "P")
	if err != nil || w == nil || w.Draining || !w.ParticipantRouting || !w.PrivateChannels || w.AgentID != "devkord" || w.Access == nil ||
		!w.Access.ConnectorInput || !w.Access.LocalFiles || !w.Access.LocalFilesOriginal || w.Access.ScopeContext["policy_space_id"] != "devkord-members" {
		return nil
	}
	key := conversation.Key{Source: e.SourceID, Workflow: w.ID, Channel: a.Delivery.Chat, Root: a.Delivery.Thread}
	snap, err := e.API.Snapshot(ctx, key)
	if err != nil || len(snap.Sessions) < 2 {
		return nil
	}
	latest := snap.Sessions[len(snap.Sessions)-1]
	if latest.ID != sid || len(latest.Runs) != 1 || latest.ExternalKey != key.External() || !latest.LocalFiles {
		return nil
	}
	before := latest.Hooks.ConnectorBefore
	if before == "" {
		before = latest.Hooks.Before
	}
	resume := before == attachments.Hash([]byte(sandbox.ContinuationBeforeRun(w.LocalBeforeRunPython)))
	if !resume && before != attachments.Hash([]byte(sandbox.DraftBeforeRun(w.LocalBeforeRunPython))) {
		return nil
	}
	now := latest.Runs[0]
	if now.SessionID != sid || now.ID != rid || now.Number != 1 || now.Status != "starting" || now.CancelRequested || now.FinishedAt != nil {
		return nil
	}
	return &replacementSession{w, key, snap, latest, resume}
}

// Authenticate the original and the new assignment independently.
func (e *Engine) sameRecipients(ctx context.Context, a agentcontract.Assignment, view *replacementSession, prior conversation.Session, old conversation.Run) bool {
	w, key, latest := view.w, view.key, view.latest
	now := latest.Runs[0]
	var subjects []string
	for _, pair := range []struct {
		s conversation.Session
		r conversation.Run
	}{{latest, now}, {prior, old}} {
		s := pair.s
		if !slices.Contains(s.Services, "kord") || !slices.Contains(s.Services, "local-output") {
			return false
		}
		env, err := contract(s, pair.r)
		if err != nil || !env.LocalFilesOriginal || !env.ConnectorInput || !env.LocalFiles || env.AccessProof == nil || env.AccessContext == nil || env.Report != nil {
			return false
		}
		accepted, err := e.participantAssignment(*w, key, env)
		if err != nil || accepted.ScheduledText != nil || accepted.Author != a.Author || !slices.Equal(accepted.Readers, a.Readers) ||
			attachments.ObjectHash(accepted.Audience) != attachments.ObjectHash(a.Audience) || attachments.ObjectHash(accepted.ProviderContext) != attachments.ObjectHash(a.ProviderContext) {
			return false
		}
		if s.ID == latest.ID {
			if accepted.Confirmation.Digest != a.Confirmation.Digest || accepted.InvocationID != a.InvocationID {
				return false
			}
			subjects = env.AccessProof.AudienceSubjects
		} else if accepted.InvocationID == a.InvocationID || !slices.Equal(subjects, env.AccessProof.AudienceSubjects) {
			return false
		}
		post, err := e.MM.Post(ctx, env.Anchor)
		if err != nil || post.ID != env.Anchor || post.UserID != a.Author.ID || post.ChannelID != key.Channel || post.Root() != key.Root || post.DeleteAt != 0 ||
			!slices.Contains(env.TriggerIDs, post.ID) || !slices.Contains(env.Versions, conversation.PostVersion(post)) {
			return false
		}
	}
	return true
}

// Reconstruct the published output solely from its original receipt and journal.
func (e *Engine) publishedDraft(ctx context.Context, a agentcontract.Assignment, view *replacementSession) (attachments.InputFile, bool) {
	var none attachments.InputFile
	w, key, snap, latest := view.w, view.key, view.snap, view.latest
	sid := latest.ID
	journal, ok := e.API.(delivery.Journal)
	if !ok {
		return none, false
	}
	p := delivery.Publisher{MM: e.MM, Key: key, BotID: e.Bot.ID, Journal: journal}
	if p.Refresh(ctx) != nil {
		return none, false
	}
	// An unqualified continuation must not choose between bot files. The
	// post supplies a locator only. Core's journal below must corroborate it.
	var receipt delivery.Receipt
	var postID, fileID string
	for _, reply := range p.Posts {
		if reply.DeleteAt != 0 || reply.UserID != e.Bot.ID || len(reply.FileIDs) == 0 {
			continue
		}
		if postID != "" || reply.Root() != key.Root || reply.ChannelID != key.Channel || len(reply.FileIDs) != 1 ||
			json.Unmarshal(reply.Props[delivery.Property], &receipt) != nil || receipt.SessionID == sid ||
			receipt.Source != key.Source || receipt.Workflow != key.Workflow || receipt.SessionID == "" || receipt.RunID == "" {
			return none, false
		}
		postID, fileID = reply.ID, reply.FileIDs[0]
	}
	if postID == "" || fileID == "" || uuid.Validate(receipt.SessionID) != nil || uuid.Validate(receipt.RunID) != nil {
		return none, false
	}
	i := slices.IndexFunc(snap.Sessions, func(s conversation.Session) bool { return s.ID == receipt.SessionID })
	if i < 0 {
		return none, false
	}
	prior := snap.Sessions[i]
	if (prior.SandboxState != "deleting" && prior.SandboxState != "deleted") || prior.ExternalKey != key.External() || !prior.LocalFiles || !prior.CreatedAt.Before(latest.CreatedAt) {
		return none, false
	}
	index := slices.IndexFunc(prior.Runs, func(r conversation.Run) bool { return r.ID == receipt.RunID })
	if index < 0 {
		return none, false
	}
	old := prior.Runs[index]
	if old.SessionID != prior.ID || old.Status != "completed" || old.AgentStatus != "completed" || old.CancelRequested || old.StopReason != "" ||
		old.FinishedAt == nil || old.FinishedAt.IsZero() || old.FinishedAt.After(latest.CreatedAt) || uuid.Validate(old.FinalMessageID) != nil || len(old.Deliveries) == 0 {
		return none, false
	}
	if !e.sameRecipients(ctx, a, view, prior, old) {
		return none, false
	}
	p.Attempts = old.Deliveries
	files, err := p.ConfirmedLocalFiles(ctx, prior.ID, old.ID, old.FinalMessageID)
	if err != nil || len(files) != 1 {
		return none, false
	}
	f := files[0]
	if f.FileID != fileID || !localOriginalNamePattern.MatchString(f.Name) || !localArtifactPattern.MatchString(f.SHA256) ||
		f.ArtifactID != attachments.Hash([]byte(old.ID+":1:"+f.SHA256)) || f.Size < 1 || f.Size > 10<<20 || f.Size > w.Files.MaxOutputBytes {
		return none, false
	}
	info, err := e.MM.File(ctx, f.FileID)
	if err != nil || info.ID != f.FileID || info.PostID != postID || info.Name != f.Name || info.Size != f.Size || !delivery.ValidOriginalFile(info, key.Channel) {
		return none, false
	}
	if e.confirmCorporate(ctx, a) != nil || ctx.Err() != nil {
		return none, false
	}
	return attachments.InputFile{PostID: info.PostID, FileID: f.FileID, ChannelID: key.Channel, Name: f.Name, Size: f.Size, SHA256: f.SHA256}, true
}
