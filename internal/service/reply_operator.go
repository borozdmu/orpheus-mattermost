package service

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"os"
	"slices"
	"syscall"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

// Local custodian input, never a request from a bot, worker, model or chat.
// The reviewed digest is SHA-256 of the exact native UTF-8 bytes incl. mention.
type routeDecision struct {
	Transition                         request
	RenewExpired                       bool
	Index                              int
	Author                             agentcontract.Principal
	QuestionSHA256, Scope, Destination string
	Issued, Until                      int64
}

func (d routeDecision) original(cfg config.Config) (reference, error) {
	x := d.Transition
	marker, err := readStartup(cfg.WorkflowsDir)
	pair, ok := aliases(x)
	raw, _ := json.Marshal(pair)
	now := time.Now().Unix()
	if err != nil || marker.Phase != "released" || x.Phase != "released" || marker.Posts != nil ||
		marker.Operation != x.Operation || marker.Nonce != x.Nonce || !ok || sum(raw) != startupPin ||
		d.Index < 1 || d.Index > 2 || d.Issued <= 0 || d.Issued > now || d.Until <= now || d.Until-d.Issued > 1200 ||
		len(cfg.Workflows) != 1 || cfg.Workflows[0].Access == nil ||
		d.Author.Namespace != cfg.Workflows[0].Access.Namespace ||
		d.Author.Namespace != agentcontract.CounselReplyNamespace(cfg.Workflows[0].Mattermost.BaseURL) || d.Author.BotID != "" ||
		!config.ValidID(d.Author.ID) || d.Author.PrincipalID == "" || len(d.QuestionSHA256) != 64 {
		return reference{}, errPairUnproved
	}
	p := x.Posts[d.Index-1]
	inThread := d.Scope == "question_only" && d.Destination == p.Channel
	toAuthor := d.Scope == "author_sources" && config.ValidID(d.Destination) && d.Destination != p.Channel
	if !inThread && !toAuthor {
		return reference{}, errPairUnproved
	}
	return p, nil
}

func (e *Engine) approvedRoute(ctx context.Context, d routeDecision) (ReaderQuestion, error) {
	var zero ReaderQuestion
	ref, err := d.original(e.Config)
	if err != nil || !e.Bot.IsBot || e.Bot.ID != ref.Bot || e.Bot.DeleteAt != 0 || len(e.Config.Workflows) != 1 {
		return zero, errPairUnproved
	}
	w, err := e.Config.Workflows[0].ForChat(ref.Channel)
	if err != nil || w.ID != agentcontract.CounselWorkflow || w.AdmissionCheckpoint != nil || w.Access == nil || w.Access.Namespace != d.Author.Namespace {
		return zero, errPairUnproved
	}
	k := conversation.Key{Source: e.SourceID, Workflow: w.ID, Channel: ref.Channel, Root: ref.Root}
	p, err := e.MM.Post(ctx, ref.ID)
	if err != nil || p.ID != ref.ID || p.EditAt != 0 || p.CreateAt/60000 != ref.Minute || p.UserID != d.Author.ID || sum([]byte(p.Message)) != d.QuestionSHA256 {
		return zero, errPairUnproved
	}
	q, err := e.readerQuestion(ctx, w, k, p)
	if err != nil || q.Author != d.Author || q.Post.Message != p.Message || q.Post.CreateAt != p.CreateAt || q.Post.EditAt != 0 {
		return zero, errPairUnproved
	}
	if ref.Root != ref.ID {
		root, err := e.MM.Post(ctx, ref.Root)
		if err != nil || root.ID != ref.Root || root.RootID != "" || root.ChannelID != ref.Channel || root.DeleteAt != 0 {
			return zero, errPairUnproved
		}
	}
	if d.Scope == "author_sources" && e.verifiedDirect(ctx, q, d.Destination) != nil {
		return zero, errPairUnproved
	}
	return q, nil
}

// No admission, claims, sends or transcript output. The receiver still checks
// the signed route and Provider independently before admission and delivery.
func (e *Engine) approveRoute(ctx context.Context, d routeDecision, sign func(ed25519.PublicKey, []byte) ([]byte, error)) error {
	a := e.Replies
	if a == nil || sign == nil {
		return errPairUnproved
	}
	q, err := e.approvedRoute(ctx, d)
	if err != nil {
		return errPairUnproved
	}
	s := routeSeal{Scope: d.Scope, Destination: d.Destination, Issued: d.Issued, Until: d.Until}
	id := q.Key.Invocation(q.Post.ID).String()
	root, err := os.OpenRoot(a.evidence)
	if err != nil {
		return errPairUnproved
	}
	defer func() { _ = root.Close() }()
	name := id + ".route.json"
	lock, err := root.Open(".")
	if err != nil {
		return errPairUnproved
	}
	defer func() { _ = lock.Close() }()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errPairUnproved
	}
	info, err := root.Lstat(name)
	if d.RenewExpired {
		// Only a new independent decision for the identical source and scope.
		// Never replace a live, malformed or differently bound statement.
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1024 {
			return errPairUnproved
		}
		raw, err := root.ReadFile(name)
		var old routeSeal
		if err != nil || len(raw) > 1024 || jsonv2.Unmarshal(raw, &old, jsonv2.RejectUnknownMembers(true)) != nil ||
			old.Issued <= 0 || old.Until <= old.Issued || old.Until-old.Issued > 1200 || old.Until > d.Issued ||
			old.Scope != s.Scope || old.Destination != s.Destination || !ed25519.Verify(a.reviewer, old.statement(q), old.Signature) {
			return errPairUnproved
		}
	} else if !os.IsNotExist(err) {
		return errPairUnproved
	}
	s.Signature, err = sign(a.reviewer, s.statement(q))
	if err != nil {
		return errPairUnproved
	}
	fresh, err := e.approvedRoute(ctx, d)
	if err != nil || fresh.Roster != q.Roster || !slices.Equal(s.statement(fresh), s.statement(q)) ||
		!ed25519.Verify(a.reviewer, s.statement(fresh), s.Signature) || ctx.Err() != nil || time.Now().Unix() >= d.Until {
		return errPairUnproved
	}
	b, err := json.Marshal(s)
	if err != nil || len(b) > 1024 {
		return errPairUnproved
	}
	return installDecision(root, name, b, d.RenewExpired)
}

func ApproveCounselRoute(ctx context.Context, cfg config.Config, in io.Reader, sign func(ed25519.PublicKey, []byte) ([]byte, error)) error {
	var d routeDecision
	raw, err := io.ReadAll(io.LimitReader(in, 4097))
	if err != nil || len(raw) > 4096 || jsonv2.Unmarshal(raw, &d, jsonv2.RejectUnknownMembers(true)) != nil || len(cfg.Workflows) != 1 {
		return errPairUnproved
	}
	ref, err := d.original(cfg)
	w := cfg.Workflows[0]
	if err != nil || w.ID != agentcontract.CounselWorkflow || w.Access == nil || w.Access.BotID != ref.Bot || w.AgentID != "counsel" {
		return errPairUnproved
	}
	token, err := config.Secret(w.Mattermost.TokenEnv)
	if err != nil {
		return errPairUnproved
	}
	e := &Engine{Config: cfg, MM: mattermost.New(w.Mattermost.BaseURL, token, cfg.HTTPTimeout.Value()), Replies: loadReplyAuthority()}
	if e.Replies == nil || e.Validate(ctx) != nil {
		return errPairUnproved
	}
	return e.approveRoute(ctx, d, sign)
}

// Publish atomically under the custodian directory lock.
func installDecision(root *os.Root, name string, raw []byte, renew bool) error {
	suffix := make([]byte, 16)
	rand.Read(suffix)
	tmp := ".approval-" + hex.EncodeToString(suffix)
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	_, err = f.Write(raw)
	if err == nil {
		err = f.Chmod(0440)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if renew {
		return root.Rename(tmp, name)
	}
	return root.Link(tmp, name)
}
