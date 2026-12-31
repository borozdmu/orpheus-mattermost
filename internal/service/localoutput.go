package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

var localArtifactPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var localNamePattern = regexp.MustCompile(`^document-[0-9]{2}\.text-version\.(txt|docx|xlsx|pdf)$`)

// localOriginalNamePattern admits the agent's own file names for workflows whose
// relay verifies and passes original documents: no separators, no leading dot.
var localOriginalNamePattern = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} ._()+-]{0,119}\.(xlsx|docx|pdf|csv|txt|md)$`)

type localOutputSource interface {
	Upload(context.Context, string, string, io.Reader) (mattermost.FileInfo, error)
}

// Publish checks the attachment again after receipt recovery. A failed
// lookup at either point must pause only this run, never trigger a repair.
type originalFileSource struct {
	delivery.Source
	channel string
}

func (s originalFileSource) File(ctx context.Context, id string) (mattermost.FileInfo, error) {
	info, err := s.Source.File(ctx, id)
	if err != nil || info.ID != id || !delivery.ValidOriginalFile(info, s.channel) {
		return mattermost.FileInfo{}, delivery.ErrUnconfirmed
	}
	return info, nil
}

func uncertainOriginalWrite(err error) bool {
	status := mattermost.Status(err)
	return err != nil && (status == 0 || status == http.StatusRequestTimeout || status >= 500)
}

// Uploads without a reply have no file ID. Legacy posts can also lack a
// Core claim. While this receiver is alive, wait for a verifiable post
// instead of repeating such a write. Keep no file data or credentials.
func (e *Engine) holdOriginalWrite(run string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.uncertainOriginalWrites == nil {
		e.uncertainOriginalWrites = make(map[string]bool)
	}
	e.uncertainOriginalWrites[run] = true
}

type localManifest struct {
	Schema    int                    `json:"schema"`
	SessionID string                 `json:"session_id"`
	RunID     string                 `json:"run_id"`
	Stage     string                 `json:"stage"`
	Files     []attachments.Artifact `json:"files"`
}

var localOutputClient = func() *http.Client {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", "/run/orpheus-output/output.sock")
	}}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// localOutput consumes only a sealed, locally approved export. The model has
// neither the Mattermost token nor a file-upload capability for that channel.
func (e *Engine) localOutput(ctx context.Context, p *delivery.Publisher, s conversation.Session, r conversation.Run, env conversation.Envelope, original bool) (attachments.Output, error) {
	client := localOutputClient()
	defer client.CloseIdleConnections()
	return e.projectLocalOutput(ctx, p, s, r, env, client, original)
}

// Never publish in order to retry an acknowledgement. The relay compares the
// entire ordered vector with its seal before it can expire any original.
func confirmOriginals(ctx context.Context, client *http.Client, p *delivery.Publisher, sid, rid, mid string, expected []attachments.Artifact) error {
	if p.SkipAttachments || len(expected) == 0 {
		return nil
	}
	files, err := p.ConfirmedLocalFiles(ctx, sid, rid, mid)
	if err != nil || len(files) != len(expected) {
		return delivery.ErrUnconfirmed
	}
	ids := make([]string, len(files))
	for i, f := range files {
		if !localArtifactPattern.MatchString(f.ArtifactID) || f.ArtifactID != expected[i].ArtifactID || f.SHA256 != expected[i].SHA256 {
			return delivery.ErrConflict
		}
		ids[i] = f.ArtifactID
	}
	body, err := json.Marshal(map[string]any{"session_id": sid, "run_id": rid, "artifact_ids": ids})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://local/delivered", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return delivery.ErrUnconfirmed
	}
	defer func() { _ = resp.Body.Close() }()
	var receipt struct {
		Delivered bool `json:"delivered"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if resp.StatusCode != http.StatusOK || err != nil || len(raw) > 4096 || json.Unmarshal(raw, &receipt) != nil || !receipt.Delivered {
		return delivery.ErrUnconfirmed
	}
	return nil
}

func (e *Engine) projectLocalOutput(ctx context.Context, p *delivery.Publisher, s conversation.Session, r conversation.Run, env conversation.Envelope, client *http.Client, original bool) (attachments.Output, error) {
	output := attachments.Output{Files: []attachments.Artifact{}}
	if original {
		e.mu.Lock()
		pending := e.uncertainOriginalWrites[r.ID]
		e.mu.Unlock()
		if pending {
			return output, delivery.ErrUnconfirmed
		}
	}
	upload, ok := e.MM.(localOutputSource)
	if !ok || p.BeforeCreate == nil {
		return output, errors.New("local output transport unavailable")
	}
	completed := false
	for _, hook := range r.Hooks {
		if hook.Name == "after_run" && hook.Status == "completed" && hook.Completeness == "complete" {
			completed = true
		}
	}
	if !completed {
		// Core marks after_run as skipped on cancellation before the agent starts.
		// No result was produced; there is no attachment delivery to report.
		if r.Status == "cancelled" && r.CancelRequested && r.AgentStatus == "" && r.FinalMessageID == "" {
			for _, h := range r.Hooks {
				if h.Name == "after_run" && h.Status == "skipped" {
					return output, nil
				}
			}
		}
		return output, errors.New("local output export incomplete")
	}
	request := func(operation, artifact string, limit int64) ([]byte, error) {
		body, err := json.Marshal(map[string]string{"session_id": s.ID, "run_id": r.ID, "artifact_id": artifact})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://local"+operation, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		response, err := client.Do(req)
		if err != nil {
			if original {
				return nil, delivery.ErrUnconfirmed
			}
			return nil, errors.New("local output unavailable")
		}
		defer func() { _ = response.Body.Close() }()
		if original && (response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusRequestTimeout || response.StatusCode >= 500) {
			return nil, delivery.ErrUnconfirmed
		}
		if response.StatusCode != http.StatusOK {
			return nil, errors.New("local output rejected")
		}
		if original && operation == "/read" {
			// The sealed size is validated before requesting any bytes. Avoid
			// growing several buffers and detect a truncated HTTP body.
			data := make([]byte, limit)
			if _, err := io.ReadFull(response.Body, data); err != nil {
				return nil, delivery.ErrUnconfirmed
			}
			if n, err := io.Copy(io.Discard, io.LimitReader(response.Body, 1)); n != 0 {
				return nil, errors.New("local output exceeds limit")
			} else if err != nil {
				return nil, delivery.ErrUnconfirmed
			}
			return data, nil
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
		if err != nil && original {
			return nil, delivery.ErrUnconfirmed
		}
		if err != nil || int64(len(data)) > limit {
			return nil, errors.New("local output exceeds limit")
		}
		return data, nil
	}
	raw, err := request("/manifest", "", 16<<10)
	if err != nil {
		return output, err
	}
	var manifest localManifest
	if json.Unmarshal(raw, &manifest) != nil || manifest.Schema != 1 || manifest.SessionID != s.ID || manifest.RunID != r.ID || manifest.Stage != "sealed" || len(manifest.Files) > min(env.Request.Limits.MaxOutputFiles, 15) {
		return output, errors.New("invalid local manifest")
	}
	names, maxSize := localNamePattern, int64(4<<20)
	if original {
		names, maxSize = localOriginalNamePattern, 10<<20
	}
	seen, seenNames := map[string]bool{}, map[string]bool{}
	for _, artifact := range manifest.Files {
		if !localArtifactPattern.MatchString(artifact.ArtifactID) || !localArtifactPattern.MatchString(artifact.SHA256) || !names.MatchString(artifact.Name) || artifact.FileID != "" || artifact.Path != "" || seen[artifact.ArtifactID] || seenNames[artifact.Name] || artifact.Size < 0 || artifact.Size > min(env.Request.Limits.MaxOutputBytes, maxSize) {
			return output, errors.New("invalid local artifact")
		}
		seen[artifact.ArtifactID] = true
		seenNames[artifact.Name] = true
	}
	prepare := func(artifact *attachments.Artifact) ([]byte, error) {
		existing, found, err := p.ExistingArtifact(ctx, s.ID, r.ID, artifact.ArtifactID, artifact.SHA256)
		if err != nil {
			if original && !errors.Is(err, delivery.ErrConflict) {
				return nil, delivery.ErrUnconfirmed
			}
			return nil, err
		}
		if found {
			*artifact = existing
			return nil, nil
		}
		data, err := request("/read", artifact.ArtifactID, artifact.Size)
		if err != nil {
			return nil, err
		}
		if int64(len(data)) != artifact.Size || attachments.Hash(data) != artifact.SHA256 {
			return nil, errors.New("local artifact integrity failed")
		}
		return data, nil
	}
	// A temporary read failure late in a sealed original set must not leave
	// earlier files uploaded without any post to recover them from.
	var originals [][]byte
	if original {
		originals = make([][]byte, len(manifest.Files))
		for i := range manifest.Files {
			originals[i], err = prepare(&manifest.Files[i])
			if err != nil {
				return output, err
			}
		}
	}
	uploaded := map[string]bool{}
	send := func(ctx context.Context, artifact *attachments.Artifact, data []byte) error {
		info, err := upload.Upload(ctx, env.Channel, artifact.Name, bytes.NewReader(data))
		if err != nil {
			if original && uncertainOriginalWrite(err) {
				e.holdOriginalWrite(r.ID)
				return delivery.ErrUnconfirmed
			}
			if original && mattermost.Status(err) == http.StatusTooManyRequests {
				return delivery.ErrUnconfirmed
			}
			return err
		}
		if original && (!delivery.ValidOriginalFile(info, env.Channel) || info.PostID != "" || uploaded[info.ID]) {
			e.holdOriginalWrite(r.ID)
			return delivery.ErrUnconfirmed
		}
		if info.ID == "" || info.PostID != "" {
			return errors.New("invalid local upload receipt")
		}
		uploaded[info.ID] = true
		artifact.FileID = info.ID
		artifact.Path = "snapshot/" + artifact.ArtifactID + "/" + artifact.Name
		return nil
	}
	// For ordinary participant runs retain the verified bytes only for this
	// publication. No upload may precede the claim for its actual post.
	queued := make(map[string][]byte)
	for i, artifact := range manifest.Files {
		var data []byte
		if original {
			data, originals[i] = originals[i], nil
		} else if data, err = prepare(&artifact); err != nil {
			return output, err
		}
		if artifact.FileID != "" {
			if original && uploaded[artifact.FileID] {
				return output, delivery.ErrConflict
			}
			uploaded[artifact.FileID] = true
			output.Files = append(output.Files, artifact)
			continue
		}
		if p.BeforeClaim != nil {
			queued[artifact.ArtifactID] = data
			output.Files = append(output.Files, artifact)
			continue
		}
		// Uploading is a disclosure too. Verify the destination before both the
		// file upload and the subsequent post creation.
		if err = p.BeforeCreate(ctx); err != nil {
			if original {
				// Keep access denials visible to the normal audience handler.
				return output, errors.Join(delivery.ErrUnconfirmed, err)
			}
			return output, err
		}
		if err := send(ctx, &artifact, data); err != nil {
			return output, err
		}
		output.Files = append(output.Files, artifact)
	}
	if len(queued) != 0 {
		p.UploadPending = func(ctx context.Context, artifact *attachments.Artifact) error {
			data, ok := queued[artifact.ArtifactID]
			if !ok || artifact.FileID != "" || artifact.SHA256 != attachments.Hash(data) {
				return delivery.ErrConflict
			}
			delete(queued, artifact.ArtifactID)
			return send(ctx, artifact, data)
		}
	}
	return output, nil
}
