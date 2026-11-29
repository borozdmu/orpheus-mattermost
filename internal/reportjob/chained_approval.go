package reportjob

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
)

// Each reviewed link has its own immutable file, addressed by its
// predecessor's approval digest. Earlier files remain available for rechecks.
type ChainedApproval struct {
	SecondApproval
	StoppedRun      string `json:"stopped_run,omitempty"`
	Failure         string `json:"failure,omitempty"`
	CheckpointRun   string `json:"checkpoint_run,omitempty"`
	FirstStoppedRun string `json:"first_stopped_run,omitempty"`
}

const AfterCheckpointSchema = "orpheus.mattermost.method-approval.v4"

const ValidationPairSchema = "orpheus.mattermost.method-approval.v5"

func (a ChainedApproval) ValidationPair() bool { return a.Schema == ValidationPairSchema }

func (a ChainedApproval) AfterCheckpoint() bool { return a.Schema == AfterCheckpointSchema }

func (a ChainedApproval) Valid(card Card, prior *MethodRevision) bool {
	if !card.Valid() || prior == nil || prior.Previous == nil || !prior.valid(card) ||
		a.Job != card.Job || a.Card != card.Digest() ||
		a.Previous != prior.Approval || a.From != prior.To || !sha.MatchString(a.To) || a.To == card.Method ||
		a.Stage < prior.First || a.Position <= 0 || !sha.MatchString(a.Checkpoint) ||
		!strings.HasSuffix(a.FileName, ".pyz") || attachments.SafeName(a.FileName) != a.FileName {
		return false
	}
	switch {
	case a.ValidationPair():
		if prior.CompletedRun == "" && prior.FirstStoppedRun == "" || a.Position <= max(prior.CompletedPosition, prior.StoppedPosition) || a.Stage <= prior.First || a.Failure != "source_validation" ||
			!GUID(a.FirstStoppedRun) || !GUID(a.StoppedRun) || !GUID(a.CheckpointRun) ||
			a.FirstStoppedRun == a.StoppedRun || a.FirstStoppedRun == a.CheckpointRun || a.StoppedRun == a.CheckpointRun {
			return false
		}
	case a.FirstStoppedRun != "":
		return false
	case a.AfterCheckpoint():
		if !GUID(a.CheckpointRun) || a.StoppedRun != "" || a.Failure != "" {
			return false
		}
	case a.Schema != "orpheus.mattermost.method-approval.v3" || a.CheckpointRun != "" || a.Stage <= prior.First || !GUID(a.StoppedRun) || (a.Failure != "marker_size_rejected" && a.Failure != "unresolved_history_order_site"):
		return false
	}
	for p := prior; p != nil; p = p.Previous {
		if a.ValidationPair() {
			for _, id := range []string{p.CompletedRun, p.StoppedRun, p.FirstStoppedRun, p.StoppedCheckpointRun} {
				if id == a.CheckpointRun || id == a.FirstStoppedRun || id == a.StoppedRun {
					return false
				}
			}
		}
		if p.To == a.To || a.StoppedRun != "" && p.RegistrationRun() == a.StoppedRun {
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
	if a.AfterCheckpoint() {
		return strings.Join([]string{"@" + username, "/report-upgrade-after-checkpoint", a.Job, a.From, a.To, strconv.Itoa(a.Stage), strconv.FormatInt(a.Position, 10), a.Checkpoint, a.CheckpointRun}, " ")
	}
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
	if json.Unmarshal(raw, &a) != nil {
		return ChainedApproval{}, errors.New("invalid method approval")
	}
	fields := strings.Fields("schema job_id card_sha256 previous_approval_sha256 from_sha256 to_sha256 file_name checkpoint_sha256 position stage")
	if a.AfterCheckpoint() {
		fields = append(fields, "checkpoint_run")
	} else {
		fields = append(fields, "stopped_run", "failure")
	}
	if a.ValidationPair() {
		fields = append(fields, "first_stopped_run", "checkpoint_run")
	}
	if !exactJSONFields(raw, fields...) || !a.Valid(card, prior) {
		return ChainedApproval{}, errors.New("invalid chained method approval")
	}
	return a, nil
}
