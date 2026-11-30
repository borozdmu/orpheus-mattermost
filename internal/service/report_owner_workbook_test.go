package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

type ownerWorkbookSource struct {
	*reportMM
	recipient, sender, file, post string
	checks                        int
}

func (s *ownerWorkbookSource) RecipientCanReadFile(_ context.Context, _, channel, root, post, file, recipient, sender string) error {
	s.checks++
	if recipient == sender || root == "" || channel != s.channel.ID || post != s.post || file != s.file || recipient != s.recipient || sender != s.sender {
		return errReportBinding
	}
	return nil
}

func TestNativeOwnerCorrectionRetainsCompletedSourceAndBindsNewFile(t *testing.T) {
	f := reportExample(t)
	publishMethodResult(t, f, reportjob.CheckpointName, methodCheckpoint(t, f, 1, 990))
	methodThread(t, f)
	s, r, _ := f.stage(t)
	observed := f.api.attempts[len(f.api.attempts)-1].Envelope
	if observed.Report.Number != 2 || observed.Report.Prior == nil {
		t.Fatal("checkpoint not accepted")
	}
	cp := *observed.Report.Prior
	oldBytes := methodWorkbook(t)
	publishMethodResult(t, f, reportjob.WorkbookName, oldBytes)
	f.api.snapshot.Sessions[len(f.api.snapshot.Sessions)-1].Runs[0].FinishedAt = new(time.Now())
	methodThread(t, f)
	original := f.mm.posts[len(f.mm.posts)-1]
	owner := mattermost.Post{ID: strings.Repeat("p", 26), RootID: f.card.Thread, ChannelID: f.card.Channel, UserID: f.card.Actor, Message: "Reviewed workbook correction", CreateAt: original.CreateAt + 100, FileIDs: []string{strings.Repeat("x", 26)}}
	f.mm.posts = append(f.mm.posts, owner)
	corrected := packed(t, map[string]string{"[Content_Types].xml": "x", "xl/workbook.xml": "x", "xl/worksheets/s.xml": "corrected result"})
	file := owner.FileIDs[0]
	f.mm.data[file] = corrected
	info := mattermost.FileInfo{ID: file, PostID: owner.ID, ChannelID: f.card.Channel, UserID: f.card.Actor, DeleteAt: new(int64), Name: "Corrected.xlsx", Size: int64(len(corrected)), MIME: reportjob.WorkbookMIME}
	f.mm.infos[file] = info
	// The fixture maps the report owner and a separate personal recipient.
	reader, subject := strings.Repeat("n", 26), "77"
	if reader == f.card.Actor {
		t.Fatal("fixture must use a distinct human recipient")
	}
	source := &ownerWorkbookSource{reportMM: f.mm, recipient: reader, sender: f.card.Actor, file: file, post: owner.ID}
	f.e.MM = source
	g := reportjob.WorkbookGrant{Schema: "orpheus.report-workbook-import.v1", ID: uuid.NewString(), MethodSHA: strings.Repeat("4", 64), SourceJob: f.card.Job, CardSHA: f.card.Digest(), Source: "crm_my_live", ProviderSource: f.card.Source, Revision: f.card.Revision, Semantics: strings.Repeat("3", 64), Team: strings.Repeat("t", 26), Channel: f.card.Channel, Root: f.card.Thread, Recipient: reader, Post: owner.ID, File: file, Session: s.ID, Run: r.ID, SHA: attachments.Hash(corrected), Size: info.Size, Subject: subject, TargetJob: uuid.NewString(), Chat: 42, User: 42}
	gb, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	request := reportjob.ImportRequest{Job: g.TargetJob, Invocation: uuid.NewString(), Chat: g.Chat, User: g.User, Message: 99, GrantSHA: attachments.Hash(gb), Nonce: uuid.NewString(), Issued: time.Now().Unix()}
	c := reportjob.OwnerWorkbookCorrection{Grant: g.ID, GrantSHA: request.GrantSHA, OriginalMethod: f.card.Method, OriginalPost: original.ID, OriginalFile: original.FileIDs[0], OriginalSHA: attachments.Hash(oldBytes), OriginalSize: int64(len(oldBytes)), CheckpointPost: cp.Post, CheckpointFile: cp.File, CheckpointSHA: cp.SHA, CheckpointPosition: cp.Position, CheckpointSession: cp.Session, CheckpointRun: cp.Run, OwnerPostSHA: attachments.Hash([]byte(owner.Message)), OwnerPostAt: owner.CreateAt, Name: info.Name}
	dir := t.TempDir()
	if e := os.Chmod(dir, 0700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("MM_REPORT_IMPORT_STATE_DIR", dir)
	load := func(_ reportjob.WorkbookGrant, _ string) (reportjob.OwnerWorkbookCorrection, error) { return c, nil }
	check := func() ([]byte, error) { return f.e.readGrantedWorkbook(t.Context(), f.w, f.card, g, request, load) }
	source.recipient = ""
	if b, err := check(); err == nil || len(b) != 0 {
		t.Fatal("released despite missing personal right")
	}
	source.recipient = reader
	source.checks = 0
	for _, name := range []string{"first click", "second fetch for same click"} {
		b, e := check()
		if e != nil || !bytes.Equal(b, corrected) || source.checks != 1 {
			t.Fatalf("%s: data=%t n=%d err=%v", name, bytes.Equal(b, corrected), source.checks, e)
		}
		request.Invocation = uuid.NewString()
	}
	deny := func(t *testing.T) {
		t.Helper()
		if b, e := check(); e == nil || len(b) != 0 {
			t.Fatal("unconfirmed owner correction released")
		}
	}
	for name, fn := range map[string]func(*reportjob.OwnerWorkbookCorrection){"changed checkpoint": func(c *reportjob.OwnerWorkbookCorrection) { c.CheckpointPosition++ }, "wrong input": func(c *reportjob.OwnerWorkbookCorrection) { c.CheckpointFile = strings.Repeat("z", 26) }, "wrong original file": func(c *reportjob.OwnerWorkbookCorrection) { c.OriginalFile = file }, "wrong original SHA": func(c *reportjob.OwnerWorkbookCorrection) { c.OriginalSHA = g.SHA }, "wrong original method": func(c *reportjob.OwnerWorkbookCorrection) { c.OriginalMethod = g.MethodSHA }, "wrong post time": func(c *reportjob.OwnerWorkbookCorrection) { c.OwnerPostAt++ }, "wrong text": func(c *reportjob.OwnerWorkbookCorrection) { c.OwnerPostSHA = g.SHA }} {
		t.Run(name, func(t *testing.T) { old := c; defer func() { c = old }(); fn(&c); deny(t) })
	}
	idx := len(f.mm.posts) - 1
	for name, fn := range map[string]func(*mattermost.Post){"another author": func(p *mattermost.Post) { p.UserID = f.mm.bot }, "another channel": func(p *mattermost.Post) { p.ChannelID = strings.Repeat("m", 26) }, "edited": func(p *mattermost.Post) { p.EditAt = p.CreateAt + 1 }, "deleted": func(p *mattermost.Post) { p.DeleteAt = p.CreateAt + 1 }, "extra file": func(p *mattermost.Post) { p.FileIDs = append([]string{file}, "other") }} {
		t.Run(name, func(t *testing.T) {
			p := owner
			fn(&p)
			f.mm.posts[idx] = p
			defer func() { f.mm.posts[idx] = owner }()
			deny(t)
		})
	}
	t.Run("file owner or bytes changed", func(t *testing.T) {
		i := info
		i.UserID = f.e.Bot.ID
		f.mm.infos[file] = i
		deny(t)
		f.mm.infos[file] = info
		f.mm.data[file] = oldBytes
		defer func() { f.mm.data[file] = corrected }()
		deny(t)
	})
	t.Run("sidecar lost before delivery", func(t *testing.T) {
		n := 0
		usual := load
		defer func() { load = usual }()
		load = func(reportjob.WorkbookGrant, string) (reportjob.OwnerWorkbookCorrection, error) {
			n++
			if n == 2 {
				return c, errors.New("removed")
			}
			return c, nil
		}
		deny(t)
	})
}
