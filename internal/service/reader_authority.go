package service

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
)

// The independent reviewer's decision selects the permitted input scope.
// It neither attests an actual sandbox nor authorizes disclosure of an answer.
// Both later proofs are checked by Core, including the exact text at claim.
type ReplyAuthority struct {
	evidence string
	reviewer ed25519.PublicKey
}

func loadReplyAuthority() *ReplyAuthority {
	dir := os.Getenv("ORPHEUS_MM_REPLY_EVIDENCE")
	encoded := os.Getenv("ORPHEUS_MM_REPLY_REVIEW_PUBLIC_KEY")
	key, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if !filepath.IsAbs(dir) || dir == "/" || filepath.Clean(dir) != dir || err != nil || len(key) != ed25519.PublicKeySize || base64.StdEncoding.EncodeToString(key) != encoded {
		return nil
	}
	return &ReplyAuthority{dir, key}
}

type routeSeal struct {
	Scope       string `json:"scope"`
	Destination string `json:"destination"`
	Issued      int64  `json:"issued"`
	Until       int64  `json:"until"`
	Signature   []byte `json:"signature"`
}

// Reconstruct the signed input from the original authenticated message.
// No decision field comes from chat content, model output or a client flag.
func (s routeSeal) statement(q ReaderQuestion) []byte {
	b, _ := json.Marshal([]any{"orpheus.mm.v1/route", q.Key.Invocation(q.Post.ID), q.binding(), q.Author, q.Post.Message, s.Scope, s.Destination, s.Issued, s.Until})
	return b
}

func (a *ReplyAuthority) ChooseReply(ctx context.Context, q ReaderQuestion) (string, string, error) {
	if a == nil || ctx.Err() != nil {
		return "", "", errReplyUnconfirmed
	}
	root, err := os.OpenRoot(a.evidence)
	if err != nil {
		return "", "", errReplyUnconfirmed
	}
	defer func() { _ = root.Close() }()
	name := q.Key.Invocation(q.Post.ID).String() + ".route.json"
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1024 {
		return "", "", errReplyUnconfirmed
	}
	f, err := root.Open(name)
	if err != nil {
		return "", "", errReplyUnconfirmed
	}
	defer func() { _ = f.Close() }()
	var s routeSeal
	raw, err := io.ReadAll(io.LimitReader(f, 1025))
	now := time.Now().Unix()
	if err != nil || len(raw) > 1024 || jsonv2.Unmarshal(raw, &s, jsonv2.RejectUnknownMembers(true)) != nil ||
		s.Issued <= 0 || s.Issued > now || s.Until <= now || s.Until-s.Issued > 1200 || len(a.reviewer) != ed25519.PublicKeySize ||
		!ed25519.Verify(a.reviewer, s.statement(q), s.Signature) {
		return "", "", errReplyUnconfirmed
	}
	switch {
	case s.Scope == "question_only" && s.Destination == q.Key.Channel:
		return "public_text", "", nil
	case s.Scope == "author_sources" && config.ValidID(s.Destination) && s.Destination != q.Key.Channel:
		return "author_dm", s.Destination, nil
	}
	return "", "", errReplyUnconfirmed
}
