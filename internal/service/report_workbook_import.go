package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

type workbookRecipient interface {
	RecipientCanReadFile(context.Context, string, string, string, string, string, string, string) error
	Download(context.Context, string, int64) ([]byte, error)
}

func (m *Manager) importWorkbook(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	grant := r.PathValue("job")
	secret, err := reportjob.ImportSecret()
	if err != nil || r.Method != "POST" || r.PathValue("action") != "result" || r.URL.RawQuery != "" || !reportjob.GUID(grant) || len(r.Header.Values("Authorization")) != 1 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4097))
	if err != nil || len(raw) > 4096 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	req, ok := reportjob.VerifyImportRequest(raw, r.Header.Get("Authorization"), secret, time.Now())
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	g, err := reportjob.LoadWorkbookGrant(grant, req.GrantSHA)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			w.WriteHeader(http.StatusTooEarly)
		} else {
			w.WriteHeader(http.StatusForbidden)
		}
		return
	}
	card, err := loadReportCard()
	if err != nil || g.TargetJob != req.Job || g.Chat != req.Chat || g.User != req.User || g.SourceJob != card.Job || g.CardSHA != card.Digest() || card.Channel != g.Channel || card.Thread != g.Root || card.Source != g.ProviderSource || card.Revision != g.Revision {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	for _, connection := range m.connections {
		e := connection.runtime.Engine
		route, err := e.corporateRoute(card.Channel, "P")
		if err != nil || !workbookRoute(*route, card) || route.Access == nil || route.Draining || !route.Access.VerifyAccountCards || e.SourceID != route.Mattermost.Source(route.Access.BotID) {
			continue
		}
		deadline := time.Now().Add(55 * time.Second)
		control := http.NewResponseController(w)
		if err := control.SetWriteDeadline(deadline.Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		data, err := e.importFinalWorkbook(ctx, *route, card, g, req)
		if err == nil {
			_, err = reportjob.LoadWorkbookGrant(grant, req.GrantSHA)
		}
		if err != nil {
			if temporaryReportError(err) && !errors.Is(err, context.Canceled) {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusForbidden)
			}
			return
		}
		currentSecret, err := reportjob.ImportSecret()
		if err != nil || currentSecret != secret || time.Now().Unix()-req.Issued > 60 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", reportjob.WorkbookMIME)
		w.Header().Set("X-Orpheus-File-SHA256", g.SHA)
		w.Header().Set("X-Orpheus-Grant-SHA256", req.GrantSHA)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(data)
		return
	}
	w.WriteHeader(http.StatusForbidden)
}

func hasWorkbookRecipient(readers []agentcontract.Principal, g reportjob.WorkbookGrant, ns string) bool {
	for _, p := range readers {
		if p.ID == g.Recipient && p.Namespace == ns && p.PrincipalID == g.Subject && p.BotID == "" {
			return true
		}
	}
	return false
}

// The protected card pins a single source thread. This lookup never selects
// a route for new work or supplies permissions to the workbook recipient.
func workbookRoute(w config.Workflow, card reportjob.Card) bool {
	return w.ID == card.Workflow || w.ParticipantRouting && slices.Contains(w.HistoryNamespaces, card.Workflow)
}

func (e *Engine) importFinalWorkbook(ctx context.Context, w config.Workflow, card reportjob.Card, g reportjob.WorkbookGrant, request reportjob.ImportRequest) ([]byte, error) {
	return e.readGrantedWorkbook(ctx, w, card, g, request, reportjob.LoadOwnerWorkbookCorrection)
}

func (e *Engine) readGrantedWorkbook(ctx context.Context, w config.Workflow, card reportjob.Card, g reportjob.WorkbookGrant, request reportjob.ImportRequest,
	loadCorrection func(reportjob.WorkbookGrant, string) (reportjob.OwnerWorkbookCorrection, error)) ([]byte, error) {
	mm, ok := e.MM.(workbookRecipient)
	if !ok || w.Access == nil || !workbookRoute(w, card) {
		return nil, errReportBinding
	}
	key := conversation.Key{Source: e.SourceID, Workflow: card.Workflow, Channel: card.Channel, Root: card.Thread}
	snap, err := e.API.Snapshot(ctx, key)
	if err != nil {
		return nil, err
	}
	s, r, err := completedWorkbookRun(snap, key, g)
	if err != nil {
		return nil, err
	}
	source := w
	if w.ParticipantRouting && slices.Contains(w.HistoryNamespaces, card.Workflow) {
		source.ID = card.Workflow
		recorded, readErr := contract(*s, *r)
		if readErr != nil || recorded.Report == nil || recorded.Key() != key {
			return nil, errReportBinding
		}
		source, err = reportHistoryBinding(ctx, source, recorded, card, e.SourceID)
		if err != nil {
			return nil, err
		}
	}
	env, err := protectedContract(s, r, source, key)
	if err != nil || env.Report == nil || !env.Report.Valid(card) || !reportInputBound(source, env, card) || !reportMethodInputBound(env, card) {
		return nil, errReportBinding
	}
	method := card.Method
	if env.Report.Method != nil {
		method = env.Report.Method.To
	}
	original := g
	var correction *reportjob.OwnerWorkbookCorrection
	if method != g.MethodSHA {
		doc, err := loadCorrection(g, request.GrantSHA)
		if err != nil || method != doc.OriginalMethod || !doc.MatchesCheckpoint(env.Report.Prior) {
			return nil, errReportBinding
		}
		correction = &doc
		original.Post, original.File, original.SHA, original.Size = doc.OriginalPost, doc.OriginalFile, doc.OriginalSHA, doc.OriginalSize
	}
	a, err := reportAssignment(env, card, e.SourceID)
	if err != nil || a.ReportJob == nil {
		return nil, errReportBinding
	}
	if _, err = e.reportCommand(ctx, card, env); err != nil {
		return nil, err
	}
	j, err := reportAuthorityJournal(card, env.Report)
	if err != nil {
		return nil, err
	}
	err = j.VerifyDeliveredWorkbook(ctx, reportjob.PublicationEvent{Stage: env.Report.Number, Run: r.ID, Invocation: a.InvocationID.String(), Digest: a.ReportJob.BindingSHA256, Source: e.SourceID, File: original.File, ResultSHA: original.SHA, Size: original.Size})
	_ = j.File.Close()
	if err != nil {
		return nil, err
	}
	posts, err := e.MM.Thread(ctx, card.Thread)
	if err != nil {
		return nil, err
	}
	out, artifact, err := e.reportReceipt(ctx, &delivery.Publisher{Posts: posts}, env, *r)
	if err != nil {
		return nil, err
	}
	sourceIndex := slices.IndexFunc(posts, func(post mattermost.Post) bool { return finalWorkbookPost(post, original.Post) })
	if out == nil || out.Post != original.Post || out.File != original.File || out.SHA != original.SHA || artifact.Name != reportjob.WorkbookName || artifact.Size != original.Size || sourceIndex < 0 {
		return nil, errReportBinding
	}
	sender := e.Bot.ID
	if correction != nil {
		origin := reportRequest{e: e, w: source, card: card, env: env, run: *r}
		if _, err := origin.checkpointReceipt(ctx, snap, &delivery.Publisher{Posts: posts}); err != nil {
			return nil, err
		}
		if correction.OwnerPostAt <= posts[sourceIndex].CreateAt || card.Actor == e.Bot.ID {
			return nil, errReportBinding
		}
		if err := e.ownerWorkbookPost(ctx, card, g, *correction); err != nil {
			return nil, err
		}
		sender = card.Actor
	}
	check := func() error {
		readers, err := corporateReaders(w, []string{g.Recipient})
		if err != nil {
			return err
		}
		if !hasWorkbookRecipient(readers, g, w.Access.Namespace) {
			return errReportBinding
		}
		return mm.RecipientCanReadFile(ctx, g.Team, g.Channel, g.Root, g.Post, g.File, g.Recipient, sender)
	}
	if err = reportjob.ConfirmWorkbookImport(ctx, g, request, check); err != nil {
		return nil, err
	}
	result, err := mm.Download(ctx, g.File, g.Size)
	if err != nil {
		return nil, err
	}
	if int64(len(result)) != g.Size || attachments.Hash(result) != g.SHA {
		return nil, errReportBinding
	}
	finalPost, err := e.MM.Post(ctx, original.Post)
	if err != nil {
		return nil, err
	}
	if !finalWorkbookPost(finalPost, original.Post) {
		return nil, errReportBinding
	}
	final, artifact, err := e.reportReceipt(ctx, &delivery.Publisher{Posts: []mattermost.Post{finalPost}}, env, *r)
	if err != nil {
		return nil, err
	}
	if final == nil || *final != *out || artifact.Size != original.Size || artifact.Name != reportjob.WorkbookName {
		return nil, errReportBinding
	}
	if correction != nil {
		if err := e.ownerWorkbookPost(ctx, card, g, *correction); err != nil {
			return nil, err
		}
		doc, err := loadCorrection(g, request.GrantSHA)
		if err != nil || doc != *correction {
			return nil, errReportBinding
		}
		return result, nil
	}
	info, err := e.MM.File(ctx, g.File)
	if err != nil {
		return nil, err
	}
	if info.ID != g.File || info.PostID != g.Post || info.ChannelID != g.Channel || info.UserID != e.Bot.ID || info.DeleteAt == nil || *info.DeleteAt != 0 {
		return nil, errReportBinding
	}
	return result, nil
}

func finalWorkbookPost(post mattermost.Post, id string) bool {
	var receipt delivery.Receipt
	return post.ID == id && post.Type == "" && post.CreateAt > 0 && post.EditAt == 0 && post.DeleteAt == 0 &&
		json.Unmarshal(post.Props[delivery.Property], &receipt) == nil && !receipt.Temporary && receipt.ReportPosition == 0
}

func completedWorkbookRun(snap conversation.Snapshot, key conversation.Key, g reportjob.WorkbookGrant) (*conversation.Session, *conversation.Run, error) {
	var session *conversation.Session
	var run *conversation.Run
	for i := range snap.Sessions {
		s := &snap.Sessions[i]
		if s.ID != g.Session {
			continue
		}
		if session != nil || s.ExternalKey != key.External() {
			return nil, nil, errReportBinding
		}
		session = s
		for j := range s.Runs {
			r := &s.Runs[j]
			if r.ID != g.Run {
				continue
			}
			if run != nil || r.SessionID != s.ID || r.Status != "completed" || r.CancelRequested || r.FinishedAt == nil {
				return nil, nil, errReportBinding
			}
			run = r
		}
	}
	if run == nil {
		return nil, nil, errReportBinding
	}
	return session, run, nil
}

// ownerWorkbookPost verifies native ownership independently of the receiver's
// ability to download the file. Human publications have no bot delivery receipt.
func (e *Engine) ownerWorkbookPost(ctx context.Context, card reportjob.Card, g reportjob.WorkbookGrant, c reportjob.OwnerWorkbookCorrection) error {
	post, err := e.MM.Post(ctx, g.Post)
	if err != nil {
		return err
	}
	if post.ID != g.Post || post.UserID != card.Actor || post.RootID != card.Thread || post.ChannelID != card.Channel ||
		post.CreateAt != c.OwnerPostAt || post.DeleteAt != 0 || post.EditAt != 0 || post.Type != "" ||
		post.Props[delivery.Property] != nil || attachments.Hash([]byte(post.Message)) != c.OwnerPostSHA || !slices.Equal(post.FileIDs, []string{g.File}) {
		return errReportBinding
	}
	info, err := e.MM.File(ctx, g.File)
	if err != nil {
		return err
	}
	if info.ID != g.File || info.ChannelID != card.Channel || info.PostID != g.Post || info.UserID != card.Actor ||
		info.Name != c.Name || info.MIME != reportjob.WorkbookMIME || info.Size != g.Size || info.DeleteAt == nil || *info.DeleteAt != 0 {
		return errReportBinding
	}
	return nil
}
