package reportjob

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
)

// Each reviewed link has its own immutable file, addressed by its
// predecessor's approval digest. Earlier files remain available for rechecks.
type ChainedApproval struct {
	SecondApproval
	StoppedRun string `json:"stopped_run"`
	Failure    string `json:"failure"`
}

func (a ChainedApproval) Valid(card Card, prior *MethodRevision) bool {
	if !card.Valid() || prior == nil || prior.Previous == nil || !prior.valid(card) ||
		a.Schema != "orpheus.mattermost.method-approval.v3" || a.Job != card.Job || a.Card != card.Digest() ||
		a.Previous != prior.Approval || a.From != prior.To || !sha.MatchString(a.To) || a.To == card.Method ||
		a.Stage <= prior.First || a.Position <= 0 || !sha.MatchString(a.Checkpoint) || !GUID(a.StoppedRun) ||
		!strings.HasSuffix(a.FileName, ".pyz") || attachments.SafeName(a.FileName) != a.FileName ||
		(a.Failure != "marker_size_rejected" && a.Failure != "unresolved_history_order_site") {
		return false
	}
	for p := prior; p != nil; p = p.Previous {
		if p.To == a.To || p.StoppedRun == a.StoppedRun {
			return false
		}
	}
	return true
}

func (a ChainedApproval) Digest() string {
	data, _ := json.Marshal(a)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (a ChainedApproval) Command(username string) string {
	return a.SecondApproval.Command(username) + " " + a.StoppedRun
}

func LoadChainedApproval(card Card, prior *MethodRevision) (ChainedApproval, error) {
	var a ChainedApproval
	dir := os.Getenv("MM_REPORT_METHOD_APPROVAL_DIR")
	if dir == "" {
		return a, os.ErrNotExist
	}
	if prior == nil || !sha.MatchString(prior.Approval) || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return a, errors.New("invalid method approval location")
	}
	raw, err := readMethodApproval(filepath.Join(dir, prior.Approval+".json"))
	if err != nil {
		return a, err
	}
	if !exactJSONFields(raw, "schema", "job_id", "card_sha256", "previous_approval_sha256", "from_sha256", "to_sha256", "file_name", "checkpoint_sha256", "position", "stage", "stopped_run", "failure") ||
		json.Unmarshal(raw, &a) != nil || !a.Valid(card, prior) {
		return ChainedApproval{}, errors.New("invalid chained method approval")
	}
	return a, nil
}
