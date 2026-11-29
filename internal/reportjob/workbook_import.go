package reportjob

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const ImportAuthorization = "Orpheus-Report-Import "
const WorkbookMIME = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
const maxImportWorkbookSize = 20_000_000

type WorkbookGrant struct {
	Schema         string `json:"schema"`
	ID             string `json:"grant_id"`
	SourceJob      string `json:"source_job_id"`
	CardSHA        string `json:"source_card_sha256"`
	Source         string `json:"source_id"`
	ProviderSource string `json:"provider_source"`
	Revision       string `json:"source_revision"`
	MethodSHA      string `json:"source_method_sha256"`
	Semantics      string `json:"semantics_sha256"`
	Team           string `json:"mm_team_id"`
	Channel        string `json:"mm_channel_id"`
	Root           string `json:"mm_root_post_id"`
	Recipient      string `json:"mm_recipient_id"`
	Post           string `json:"mm_post_id"`
	File           string `json:"mm_file_id"`
	Session        string `json:"source_session_id"`
	Run            string `json:"source_run_id"`
	SHA            string `json:"file_sha256"`
	Size           int64  `json:"file_size"`
	Subject        string `json:"corporate_subject"`
	TargetJob      string `json:"telegram_job_id"`
	Chat           int64  `json:"telegram_chat_id"`
	User           int64  `json:"telegram_user_id"`
}

func LoadWorkbookGrant(grant, digest string) (WorkbookGrant, error) {
	var g WorkbookGrant
	dir := os.Getenv("MM_REPORT_IMPORT_GRANT_DIR")
	if !GUID(grant) || !sha.MatchString(digest) || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return g, errors.New("invalid workbook grant location")
	}
	raw, err := readMethodApproval(filepath.Join(dir, grant+".json"))
	if err != nil {
		return g, err
	}
	s := sha256.Sum256(raw)
	if hex.EncodeToString(s[:]) != digest || !exactJSONFields(raw, strings.Fields("schema grant_id source_job_id source_card_sha256 source_id provider_source source_revision source_method_sha256 semantics_sha256 mm_team_id mm_channel_id mm_root_post_id mm_recipient_id mm_post_id mm_file_id source_session_id source_run_id file_sha256 file_size corporate_subject telegram_job_id telegram_chat_id telegram_user_id")...) || json.Unmarshal(raw, &g) != nil ||
		g.Schema != "orpheus.report-workbook-import.v1" || g.ID != grant || !GUID(g.SourceJob) || !GUID(g.TargetJob) || g.TargetJob == g.SourceJob || !GUID(g.Session) || !GUID(g.Run) || g.Chat <= 0 || g.User != g.Chat || g.Size <= 0 || g.Size > maxImportWorkbookSize || !source.MatchString(g.Subject) || !source.MatchString(g.Source) || !source.MatchString(g.ProviderSource) || !source.MatchString(g.Revision) {
		return WorkbookGrant{}, errors.New("invalid workbook grant")
	}
	for _, sv := range []string{g.SHA, g.CardSHA, g.MethodSHA, g.Semantics} {
		if !sha.MatchString(sv) {
			return WorkbookGrant{}, errors.New("invalid workbook grant digest")
		}
	}
	for _, sv := range []string{g.Team, g.Channel, g.Root, g.Recipient, g.Post, g.File} {
		if !id.MatchString(sv) {
			return WorkbookGrant{}, errors.New("invalid workbook grant identity")
		}
	}
	return g, nil
}

type ImportRequest struct {
	Job        string `json:"job_id"`
	Invocation string `json:"invocation_id"`
	Chat       int64  `json:"telegram_chat_id"`
	User       int64  `json:"telegram_user_id"`
	Message    int64  `json:"telegram_message_id"`
	GrantSHA   string `json:"grant_sha256"`
	Nonce      string `json:"nonce"`
	Issued     int64  `json:"issued_at"`
}

func VerifyImportRequest(raw []byte, auth, secret string, now time.Time) (ImportRequest, bool) {
	var r ImportRequest
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("orpheus.report-import.v1\n"))
	mac.Write(raw)
	if len(secret) < 32 || !hmac.Equal([]byte(auth), []byte(ImportAuthorization+hex.EncodeToString(mac.Sum(nil)))) ||
		!exactJSONFields(raw, strings.Fields("job_id invocation_id telegram_chat_id telegram_user_id telegram_message_id grant_sha256 nonce issued_at")...) || json.Unmarshal(raw, &r) != nil || !GUID(r.Job) || !GUID(r.Invocation) || !GUID(r.Nonce) || !sha.MatchString(r.GrantSHA) || r.Chat <= 0 || r.User != r.Chat || r.Message <= 0 || r.Issued < now.Add(-time.Minute).Unix() || r.Issued > now.Add(5*time.Second).Unix() {
		return ImportRequest{}, false
	}
	return r, true
}

// VerifyDeliveredWorkbook only reads the authenticated journal, under its existing lock.
func (p *Publication) VerifyDeliveredWorkbook(ctx context.Context, evidence PublicationEvent) error {
	return p.visit(ctx, evidence, readDeliveredFile, nil, nil)
}

func ImportSecret() (string, error) {
	name := os.Getenv("MM_REPORT_IMPORT_SECRET_FILE")
	raw, err := readOperatorFile(name, true)
	if err != nil {
		return "", err
	}
	secret := strings.TrimSuffix(string(raw), "\n")
	if !sha.MatchString(secret) || secret == os.Getenv("ORPHEUS_AUDIENCE_SECRET") {
		return "", errors.New("invalid import credential")
	}
	return secret, nil
}
