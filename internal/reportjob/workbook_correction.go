package reportjob

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// OwnerWorkbookCorrection binds a separately reviewed native owner post to a
// completed report and the checkpoint used to reproduce the corrected bytes.
type OwnerWorkbookCorrection struct {
	Schema             string `json:"schema"`
	Grant              string `json:"grant_id"`
	GrantSHA           string `json:"grant_sha256"`
	OriginalPost       string `json:"original_post_id"`
	OriginalFile       string `json:"original_file_id"`
	OriginalSHA        string `json:"original_file_sha256"`
	OriginalSize       int64  `json:"original_file_size"`
	OriginalMethod     string `json:"original_method_sha256"`
	CheckpointPost     string `json:"checkpoint_post_id"`
	CheckpointFile     string `json:"checkpoint_file_id"`
	CheckpointRun      string `json:"checkpoint_run_id"`
	CheckpointSession  string `json:"checkpoint_session_id"`
	CheckpointSHA      string `json:"checkpoint_sha256"`
	CheckpointPosition int64  `json:"checkpoint_position"`
	OwnerPostAt        int64  `json:"owner_post_at"`
	OwnerPostSHA       string `json:"owner_post_sha256"`
	Name               string `json:"file_name"`
}

func LoadOwnerWorkbookCorrection(g WorkbookGrant, grantSHA string) (OwnerWorkbookCorrection, error) {
	var zero OwnerWorkbookCorrection
	dir := os.Getenv("MM_REPORT_IMPORT_GRANT_DIR")
	if !GUID(g.ID) || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return zero, errors.New("invalid correction location")
	}
	raw, err := readMethodApproval(filepath.Join(dir, g.ID+".owner-correction.json"))
	if err != nil {
		return zero, err
	}
	return decodeOwnerWorkbookCorrection(raw, g, grantSHA)
}

func decodeOwnerWorkbookCorrection(raw []byte, g WorkbookGrant, grantSHA string) (OwnerWorkbookCorrection, error) {
	var c OwnerWorkbookCorrection
	valid := exactJSONFields(raw, strings.Fields("schema grant_id grant_sha256 original_post_id original_file_id original_file_sha256 original_file_size original_method_sha256 checkpoint_post_id checkpoint_file_id checkpoint_run_id checkpoint_session_id checkpoint_sha256 checkpoint_position owner_post_at owner_post_sha256 file_name")...) &&
		json.Unmarshal(raw, &c) == nil && c.Schema == "orpheus.mattermost.owner-workbook-correction.v1" &&
		c.Grant == g.ID && c.GrantSHA == grantSHA && sha.MatchString(grantSHA) &&
		id.MatchString(c.OriginalPost) && id.MatchString(c.OriginalFile) && id.MatchString(c.CheckpointPost) && id.MatchString(c.CheckpointFile) &&
		c.OriginalPost != g.Post && c.CheckpointPost != g.Post && c.CheckpointPost != c.OriginalPost &&
		c.OriginalFile != g.File && c.CheckpointFile != g.File && c.CheckpointFile != c.OriginalFile &&
		sha.MatchString(c.OriginalSHA) && c.OriginalSHA != g.SHA && c.OriginalSize > 0 && c.OriginalSize <= maxImportWorkbookSize &&
		sha.MatchString(c.OriginalMethod) && c.OriginalMethod != g.MethodSHA &&
		GUID(c.CheckpointRun) && GUID(c.CheckpointSession) && c.CheckpointRun != g.Run && c.CheckpointSession != g.Session &&
		sha.MatchString(c.CheckpointSHA) && c.CheckpointPosition > 0 &&
		c.OwnerPostAt > 0 && sha.MatchString(c.OwnerPostSHA) && len(c.Name) <= 255 && len(c.Name) > 5 &&
		strings.HasSuffix(strings.ToLower(c.Name), ".xlsx") && !strings.ContainsAny(c.Name, "/\\") && strings.IndexFunc(c.Name, unicode.IsControl) < 0
	if !valid {
		return OwnerWorkbookCorrection{}, errors.New("invalid owner workbook correction")
	}
	return c, nil
}

func (c OwnerWorkbookCorrection) MatchesCheckpoint(p *Output) bool {
	return p != nil && p.Post == c.CheckpointPost && p.File == c.CheckpointFile && p.SHA == c.CheckpointSHA &&
		p.Run == c.CheckpointRun && p.Session == c.CheckpointSession && p.Position == c.CheckpointPosition
}
