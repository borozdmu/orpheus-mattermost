package conversation

import (
	"errors"
	"slices"

	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

// ApprovedReportMethod verifies all persisted approvals and binds the newest
// revision to this specific native anchor and its single submitted attachment.
func (e Envelope) ApprovedReportMethod(card reportjob.Card, approvals reportjob.MethodApprovals) (string, error) {
	if e.Report == nil || !e.Report.Valid(card) {
		return "", errors.New("invalid native report stage")
	}
	s := *e.Report
	latest := s.Method
	if latest == nil {
		return card.Method, nil
	}
	if e.Channel != card.Channel || e.Root != card.Thread || e.Workflow != card.Workflow ||
		e.Request.ChannelID != e.Channel || e.Request.RootID != e.Root || e.Request.SourceID != e.Source || e.Request.AnchorID != e.Anchor ||
		e.Anchor != latest.Post || len(e.Request.Files) != 1 || !slices.Contains(e.Versions, Version{ID: latest.Post, Hash: latest.PostHash}) {
		return "", errors.New("report method post unconfirmed")
	}
	file := e.Request.Files[0]
	if file.FileID != latest.File || file.PostID != e.Anchor || file.ChannelID != e.Channel || file.Origin != "thread" || file.Status != "" || file.Size <= 0 || file.Size > 1<<20 {
		return "", errors.New("report method file unconfirmed")
	}
	for s.Method != nil {
		name, _, err := approvals.Method(s, card, "")
		if err != nil {
			return "", err
		}
		if s.Method == latest && file.Name != name {
			return "", errors.New("report method filename changed")
		}
		s.Method = s.Method.Previous
	}
	return latest.To, nil
}
