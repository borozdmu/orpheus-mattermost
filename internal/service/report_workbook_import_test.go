package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/delivery"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

type workbookPermissionSource struct {
	*reportMM
	checks, downloads int
	denyAt            int
	downloadErr       error
}

func (s *workbookPermissionSource) RecipientCanReadFile(_ context.Context, team, channel, root, post, file, user, bot string) error {
	s.checks++
	if s.denyAt == s.checks || channel != s.channel.ID || bot != s.bot || user == bot || s.infos[file].PostID != post || root == post || team == "" {
		return errReportBinding
	}
	return nil
}
func (s *workbookPermissionSource) Download(ctx context.Context, id string, size int64) ([]byte, error) {
	s.downloads++
	if s.downloadErr != nil {
		return nil, s.downloadErr
	}
	return s.reportMM.Download(ctx, id, size)
}

func TestPrivateWorkbookImportRequiresDeliveredSourceAndPersonalPermission(t *testing.T) {
	f := singleReaderReport(t)
	source := &workbookPermissionSource{reportMM: f.mm}
	f.e.MM = source
	data := methodWorkbook(t)
	s, r, _ := f.stage(t)
	publishMethodResult(t, f, reportjob.WorkbookName, data)
	f.api.snapshot.Sessions[0].Runs[0].FinishedAt = new(time.Now())
	methodThread(t, f)
	a := testReportAssignment(t, f.api.attempts[0].Envelope)
	var reader, subject string
	for _, p := range a.Readers {
		if p.BotID == "" && p.ID != f.mm.bot {
			reader, subject = p.ID, p.PrincipalID
			break
		}
	}
	if reader == "" {
		t.Fatal("fixture has no human recipient")
	}
	post := f.mm.posts[len(f.mm.posts)-1]
	g := reportjob.WorkbookGrant{Schema: "orpheus.report-workbook-import.v1", ID: uuid.NewString(), SourceJob: f.card.Job, CardSHA: f.card.Digest(), Source: "crm_my_live", ProviderSource: f.card.Source, Revision: f.card.Revision, MethodSHA: f.card.Method, Semantics: strings.Repeat("7", 64), Team: strings.Repeat("t", 26), Channel: f.card.Channel, Root: f.card.Thread, Recipient: reader, Post: post.ID, File: post.FileIDs[0], Session: s.ID, Run: r.ID, SHA: attachments.Hash(data), Size: int64(len(data)), Subject: subject, TargetJob: uuid.NewString(), Chat: 90, User: 90}
	info := f.mm.infos[g.File]
	info.ChannelID, info.DeleteAt = g.Channel, new(int64)
	f.mm.infos[g.File] = info
	stateDir := t.TempDir()
	if err := os.Chmod(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MM_REPORT_IMPORT_STATE_DIR", stateDir)
	raw, _ := json.Marshal(g)
	req := reportjob.ImportRequest{Job: g.TargetJob, Invocation: uuid.NewString(), Chat: g.Chat, User: g.User, Message: 8, GrantSHA: attachments.Hash(raw), Nonce: uuid.NewString(), Issued: time.Now().Unix()}
	got, err := f.e.importFinalWorkbook(t.Context(), f.w, f.card, g, req)
	if err != nil || !bytes.Equal(got, data) || source.checks != 1 || source.downloads != 1 {
		t.Fatalf("confirmed file: checks=%d downloads=%d error=%v", source.checks, source.downloads, err)
	}
	t.Run("retired report source", func(t *testing.T) {
		w := migratedReport(t, f, 42)
		w.ID = "mark-participants"
		changed := g
		changed.ID = uuid.NewString()
		attempt := req
		raw, _ := json.Marshal(changed)
		attempt.GrantSHA = attachments.Hash(raw)
		savedChecks, savedDownloads := source.checks, source.downloads
		t.Cleanup(func() { source.checks, source.downloads = savedChecks, savedDownloads })
		other := w
		other.HistoryNamespaces = []string{"unrelated"}
		if _, err := f.e.importFinalWorkbook(t.Context(), other, f.card, changed, attempt); err == nil {
			t.Fatal("unregistered route accepted")
		}
		file, err := f.e.importFinalWorkbook(t.Context(), w, f.card, changed, attempt)
		if err != nil || !bytes.Equal(file, data) || source.checks != savedChecks+1 || source.downloads != savedDownloads+1 {
			t.Fatal("current permission and historical workbook required", err)
		}
		denied := migratedReport(t, f, 43)
		denied.ID = w.ID
		if _, err := f.e.importFinalWorkbook(t.Context(), denied, f.card, changed, attempt); err == nil || source.downloads != savedDownloads+1 {
			t.Fatal("changed identity read historical workbook")
		}
	})
	for name, change := range map[string]func(*reportjob.WorkbookGrant){"recipient": func(p *reportjob.WorkbookGrant) { p.Recipient = strings.Repeat("q", 26) }, "subject": func(p *reportjob.WorkbookGrant) { p.Subject = "other" }, "method": func(p *reportjob.WorkbookGrant) { p.MethodSHA = strings.Repeat("a", 64) }, "file": func(p *reportjob.WorkbookGrant) { p.File = strings.Repeat("x", 26) }, "post": func(p *reportjob.WorkbookGrant) { p.Post = strings.Repeat("y", 26) }, "digest": func(p *reportjob.WorkbookGrant) { p.SHA = strings.Repeat("0", 64) }, "size": func(p *reportjob.WorkbookGrant) { p.Size++ }, "session": func(p *reportjob.WorkbookGrant) { p.Session = uuid.NewString() }, "run": func(p *reportjob.WorkbookGrant) { p.Run = uuid.NewString() }} {
		t.Run(name, func(t *testing.T) {
			copy := g
			change(&copy)
			changedRequest := req
			changedBytes, err := json.Marshal(copy)
			if err != nil {
				t.Fatal(err)
			}
			changedRequest.GrantSHA = attachments.Hash(changedBytes)
			b, err := f.e.importFinalWorkbook(t.Context(), f.w, f.card, copy, changedRequest)
			if err == nil || len(b) != 0 {
				t.Fatal("unbound workbook returned")
			}
		})
	}
	// A second import is a continuation of the original click. The same
	// native file is verified again without a second account/role decision.
	source.denyAt = 2
	second := req
	second.Invocation = uuid.NewString()
	got, err = f.e.importFinalWorkbook(t.Context(), f.w, f.card, g, second)
	if err != nil || !bytes.Equal(got, data) || source.checks != 1 {
		t.Fatal("initial authorization was not preserved", err)
	}
	for _, kind := range []string{"edited", "system", "temporary", "checkpoint position"} {
		t.Run(kind, func(t *testing.T) {
			changed := post
			switch kind {
			case "edited":
				changed.EditAt = post.CreateAt + 1
			case "system":
				changed.Type = "system_generic"
			default:
				var receipt delivery.Receipt
				if err := json.Unmarshal(post.Props[delivery.Property], &receipt); err != nil {
					t.Fatal(err)
				}
				receipt.Temporary = kind == "temporary"
				if kind == "checkpoint position" {
					receipt.ReportPosition = 1
				}
				encoded, err := json.Marshal(receipt)
				if err != nil {
					t.Fatal(err)
				}
				changed.Props = map[string]json.RawMessage{delivery.Property: encoded}
			}
			last := len(f.mm.posts) - 1
			f.mm.posts[last] = changed
			t.Cleanup(func() { f.mm.posts[last] = post })
			if b, err := f.e.importFinalWorkbook(t.Context(), f.w, f.card, g, second); err == nil || len(b) != 0 {
				t.Fatal("changed final post returned")
			}
		})
	}
	foreign := second
	foreign.Message++
	if b, err := f.e.importFinalWorkbook(t.Context(), f.w, f.card, g, foreign); err == nil || len(b) != 0 {
		t.Fatal("another click reused the original permission")
	}
	newGrant := g
	newGrant.ID = uuid.NewString()
	if b, err := f.e.importFinalWorkbook(t.Context(), f.w, f.card, newGrant, second); err == nil || len(b) != 0 {
		t.Fatal("new grant used another authorization")
	}
	source.denyAt = 0
	t.Run("new member mapped by the current account directory", func(t *testing.T) {
		member := g
		member.ID, member.Recipient, member.Subject = uuid.NewString(), strings.Repeat("z", 26), "2027"
		if hasWorkbookRecipient(a.Readers, member, f.w.Access.Namespace) {
			t.Fatal("new member already in the historical group")
		}
		q := req
		raw, _ := json.Marshal(member)
		q.GrantSHA = attachments.Hash(raw)
		t.Setenv("ORPHEUS_LIVE_AUDIENCE", "true")
		directory := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				ID     string `json:"request_id"`
				Method string `json:"method"`
				Params struct {
					IDs []string `json:"external_ids"`
				} `json:"params"`
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Method != "external.resolve_audience_accounts" || len(in.Params.IDs) != 1 || in.Params.IDs[0] != member.Recipient {
				http.Error(w, "unexpected directory query", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"request_id": in.ID, "ok": true, "result": map[string]int{member.Recipient: 2027}})
		}))
		defer directory.Close()
		old := accountDirectoryHTTP
		accountDirectoryHTTP = directory.Client()
		t.Cleanup(func() { accountDirectoryHTTP = old })
		t.Setenv("ORPHEUS_ACCOUNT_DIRECTORY_URL", directory.URL)
		if b, err := f.e.importFinalWorkbook(t.Context(), f.w, f.card, member, q); err != nil || !bytes.Equal(b, data) {
			t.Fatal("current positive identity and file permission rejected", err)
		}
	})
	if os.Geteuid() != 0 {
		t.Log("root-owned grant wire exercised in the root Linux test profile")
		return
	}
	dir := t.TempDir()
	secret := strings.Repeat("c", 64)
	if err = os.WriteFile(filepath.Join(dir, "secret"), []byte(secret), 0400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MM_REPORT_IMPORT_SECRET_FILE", filepath.Join(dir, "secret"))
	t.Setenv("MM_REPORT_IMPORT_GRANT_DIR", dir)
	for _, size := range []int64{20_000_000, 20_000_001} {
		limited := g
		limited.ID, limited.Size = uuid.NewString(), size
		document, err := json.Marshal(limited)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, limited.ID+".json"), document, 0400); err != nil {
			t.Fatal(err)
		}
		if _, err := reportjob.LoadWorkbookGrant(limited.ID, attachments.Hash(document)); (err == nil) != (size == 20_000_000) {
			t.Fatal("personal receiver file size limit", size, err)
		}
	}
	raw, _ = json.Marshal(g)
	if err = os.WriteFile(filepath.Join(dir, g.ID+".json"), raw, 0400); err != nil {
		t.Fatal(err)
	}
	call := func(q reportjob.ImportRequest, credential string) (int, []byte, http.Header) {
		b, _ := json.Marshal(q)
		h := hmac.New(sha256.New, []byte(credential))
		h.Write([]byte("orpheus.report-import.v1\n"))
		h.Write(b)
		httpReq := httptest.NewRequest("POST", reportjob.BasePath+g.ID+"/result", bytes.NewReader(b))
		httpReq.Header.Set("Authorization", reportjob.ImportAuthorization+hex.EncodeToString(h.Sum(nil)))
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, httpReq)
		return rec.Code, rec.Body.Bytes(), rec.Header()
	}
	code, got, headers := call(req, secret)
	if code != 200 || !bytes.Equal(got, data) || headers.Get("X-Orpheus-File-SHA256") != g.SHA || headers.Get("X-Orpheus-Grant-SHA256") != req.GrantSHA {
		t.Fatalf("authenticated request: HTTP %d", code)
	}
	grantPath := filepath.Join(dir, g.ID+".json")
	for name, mutate := range map[string]func(*reportjob.WorkbookGrant){
		"public names cannot substitute for provider names": func(candidate *reportjob.WorkbookGrant) { candidate.ProviderSource = g.Source },
		"foreign provider": func(candidate *reportjob.WorkbookGrant) { candidate.ProviderSource = "other-provider" },
		"foreign revision": func(candidate *reportjob.WorkbookGrant) { candidate.Revision = "stale-v1" },
		"absent public id": func(candidate *reportjob.WorkbookGrant) { candidate.Source = "" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := g
			mutate(&changed)
			different, err := json.Marshal(changed)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(grantPath, different, 0400); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.WriteFile(grantPath, raw, 0400); err != nil {
					t.Fatal(err)
				}
			})
			newRequest := req
			newRequest.GrantSHA = attachments.Hash(different)
			if code, response, _ := call(newRequest, secret); code != http.StatusForbidden || len(response) != 0 {
				t.Fatalf("invalid upload source returned HTTP %d", code)
			}
		})
	}
	invalid := req
	invalid.Chat++
	invalid.User++
	for _, c := range []struct {
		r      reportjob.ImportRequest
		secret string
	}{{invalid, secret}, {req, "wrong"}} {
		if code, got, _ := call(c.r, c.secret); code == 200 || len(got) != 0 {
			t.Fatal("foreign import produced bytes")
		}
	}
	source.downloadErr = context.DeadlineExceeded
	if code, got, _ := call(req, secret); code != http.StatusServiceUnavailable || len(got) != 0 {
		t.Fatal("transient download", code)
	}
	source.downloadErr = nil
	f.mm.data[g.File] = []byte("damaged")
	if code, got, _ := call(req, secret); code == 200 || len(got) != 0 {
		t.Fatal("changed source returned")
	}
}
