package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
)

// localInputTransport reaches the host's local input processor. Tests replace it.
var localInputTransport = func() *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", "/run/orpheus-input/input.sock")
	}}
}

// These fixed codes contain neither message details nor transport errors.
type inputStep string

func (s inputStep) Error() string { return string(s) }

// Only the admission caller can establish that no submission was attempted.
type unsubmittedInput struct{ error }

var errLocalInputRejected = errors.New("local input rejected")

// The local processor owns extraction and masking. The sandbox receives only
// approved text. Never give it original attachments or a Mattermost credential.
func (e *Engine) projectLocalInput(ctx context.Context, p *pending) error {
	mm := e.MM
	source, ok := mm.(attachments.InputSource)
	if !ok {
		return errors.New("local file source unavailable")
	}
	transform, closeClient := localProjection(ctx)
	defer closeClient()
	messages := make([]conversation.InputMessage, 0, len(p.Messages))
	total := int64(0)
	for _, item := range p.Messages {
		post, err := mm.Post(ctx, item.PostID)
		if err != nil || post.DeleteAt != 0 || post.Root() != p.Envelope.Root || post.ChannelID != p.Envelope.Channel || post.UserID != item.Subject.ID || !slices.Contains(p.Envelope.Versions, conversation.PostVersion(post)) || !slices.Contains(p.Envelope.TriggerIDs, post.ID) {
			return inputStep("input_source_changed")
		}
		if p.Workflow.OrdinaryUse() && len(post.FileIDs) != 0 {
			return errors.New("ordinary conversation accepts text only")
		}
		var body strings.Builder
		if post.Message != "" {
			s, err := transform("text/plain", []byte(post.Message))
			if err != nil {
				if errors.Is(err, errLocalInputRejected) {
					return inputStep("input_text_rejected")
				}
				return inputStep("input_text_processor")
			}
			body.WriteString(s)
		}
		for _, id := range post.FileIDs {
			i := slices.IndexFunc(p.Envelope.Request.Files, func(f attachments.InputFile) bool {
				return f.FileID == id && f.PostID == post.ID && f.ChannelID == post.ChannelID
			})
			if i < 0 || p.Envelope.Request.Files[i].Status != "" {
				return inputStep("input_file_manifest")
			}
			f, b := attachments.Fetch(ctx, source, p.Envelope.Request, p.Envelope.Request.Files[i])
			total += int64(len(b))
			switch f.Status {
			case "ready":
			case "download_failed":
				return inputStep("input_file_download")
			case "file_limit_exceeded":
				return inputStep("input_file_limit")
			default:
				return inputStep("input_file_unavailable")
			}
			if total > p.Envelope.Request.Limits.MaxBatchBytes {
				return inputStep("input_batch_limit")
			}
			if err := e.checkInputFile(ctx, p.Envelope.Key(), f); err != nil {
				return err
			}
			mime, _, _ := strings.Cut(f.MIME, ";")
			s, err := transform(mime, b)
			if err != nil {
				if errors.Is(err, errLocalInputRejected) {
					return inputStep("input_file_rejected")
				}
				return inputStep("input_file_processor")
			}
			body.WriteString(projectionBoundary)
			body.WriteString(s)
		}
		item.Text = body.String()
		messages = append(messages, item)
	}
	p.Messages = messages
	p.Envelope.Request.Files = nil
	return nil
}

func localProjection(ctx context.Context) (func(string, []byte) (string, error), func()) {
	t := localInputTransport()
	client := &http.Client{Transport: t, Timeout: 5 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(mime string, b []byte) (string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://local/project", bytes.NewReader(b))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", mime)
		res, err := client.Do(req)
		if err != nil {
			return "", errors.New("local input processor unavailable")
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode >= 500 {
			return "", errors.New("local input processor unavailable")
		}
		if res.StatusCode != 200 {
			return "", errLocalInputRejected
		}
		out, err := io.ReadAll(io.LimitReader(res.Body, 512*1024+1))
		if err != nil || len(out) > 512*1024 || !utf8.Valid(out) {
			return "", errors.New("invalid local projection")
		}
		return string(out), nil
	}, t.CloseIdleConnections
}

const projectionBoundary = "\n\nСодержимое вложения:\n"
