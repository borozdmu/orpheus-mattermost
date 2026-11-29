package conversation

import (
	"encoding/hex"
	"errors"
	"slices"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

// ReportBinding identifies the original native command, even when an approved
// replacement has since become the current anchor. An archive is never an authority.
func (e Envelope) ReportBinding(card reportjob.Card) (string, error) {
	if e.Report == nil || !e.Report.Valid(card) || e.Source == "" || e.Workflow != card.Workflow || e.Channel != card.Channel || e.Root != card.Thread {
		return "", errors.New("unbound report authority")
	}
	var original Version
	if m := e.Report.Method; m != nil {
		for m.Previous != nil {
			m = m.Previous
		}
		original = Version{ID: m.Original, Hash: m.OriginalHash, EditedAt: m.OriginalEdited}
	} else if i := slices.IndexFunc(e.Versions, func(v Version) bool { return v.ID == e.Anchor }); i >= 0 {
		original = e.Versions[i]
	}
	raw, err := hex.DecodeString(original.Hash)
	if !config.ValidID(original.ID) || err != nil || len(raw) != 32 || hex.EncodeToString(raw) != original.Hash || original.EditedAt < 0 {
		return "", errors.New("original report command missing")
	}
	return attachments.ObjectHash([]any{"mattermost.report-authority.v1", e.Source, e.Workflow, e.Channel, e.Root, card.Actor, card.Job, card.Digest(), card.Method, original}), nil
}
