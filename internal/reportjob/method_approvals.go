package reportjob

import "errors"

var errUnconfirmedMethod = errors.New("report method approval unconfirmed")

// MethodApprovals reads each independently reviewed revision in its native format.
type MethodApprovals struct {
	First   func(Card) (MethodApproval, error)
	Second  func(Card, MethodApproval) (SecondApproval, error)
	Chained func(Card, *MethodRevision) (ChainedApproval, error)
}

func NativeMethodApprovals() MethodApprovals {
	return MethodApprovals{LoadMethodApproval, LoadSecondApproval, LoadChainedApproval}
}

func (a MethodApprovals) Method(s Stage, card Card, user string) (name, command string, err error) {
	u := s.Method
	if u == nil {
		return "", "", errUnconfirmedMethod
	}
	if u.Previous != nil && u.Previous.Previous != nil {
		a, err := a.Chained(card, u.Previous)
		if err != nil || !a.Valid(card, u.Previous) || u.FirstStoppedRun != a.FirstStoppedRun || u.Approval != a.Digest() || u.From != a.From || u.To != a.To || s.Number < u.First {
			return "", "", errUnconfirmedMethod
		}
		if a.ValidationPair() && (u.StoppedPosition != a.Position || u.StoppedCheckpointRun != a.CheckpointRun) {
			return "", "", errUnconfirmedMethod
		}
		position, checksum := a.Position, a.Checkpoint
		if a.AfterCheckpoint() {
			if !GUID(u.CompletedRun) || u.StoppedRun != "" || u.First-1 <= a.Stage || u.CompletedPosition <= a.Position {
				return "", "", errUnconfirmedMethod
			}
			position, checksum = u.CompletedPosition, u.CompletedSHA
		} else if u.CompletedRun != "" || u.StoppedRun != a.StoppedRun || u.First != a.Stage {
			return "", "", errUnconfirmedMethod
		}
		if s.Number == u.First {
			if s.Prior == nil || s.Prior.Position != position || s.Prior.SHA != checksum || a.ValidationPair() && s.Prior.Run != a.CheckpointRun || a.AfterCheckpoint() && s.Prior.Run != u.CompletedRun {
				return "", "", errUnconfirmedMethod
			}
			canRetry := a.AfterCheckpoint() || a.ValidationPair() && s.Attempt == 1
			if s.Attempt != 0 && (!canRetry || s.Storage == "" || s.Diagnostic || s.Recovery != "" || !GUID(s.RetryRun)) {
				return "", "", errUnconfirmedMethod
			}
		}
		return a.FileName, a.Command(user), nil
	}
	first, err := a.First(card)
	if err != nil {
		return "", "", err
	}
	if s.Method.Previous == nil {
		if !s.Method.Approved(first, card) {
			return "", "", errUnconfirmedMethod
		}
		return first.FileName, first.Command(user), nil
	}
	next, err := a.Second(card, first)
	if err != nil || !s.ApprovedSecond(card, first, next) {
		return "", "", errUnconfirmedMethod
	}
	return next.FileName, next.Command(user), nil
}
