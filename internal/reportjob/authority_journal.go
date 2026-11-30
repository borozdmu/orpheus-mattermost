package reportjob

import (
	"context"
	"errors"
)

var errAuthorityClosed = errors.New("report authority closure recorded")

// A dispatch is an intent at the last local HTTP boundary. It does not mean
// Core accepted the request. An authenticated cancellation of its predecessor
// must settle this exact child, including when the HTTP response was lost.
type authorityJournal struct {
	binding  string
	source   string
	children map[string]PublicationEvent // accepted Core predecessor run -> dispatched child
	close    PublicationEvent
}

func authorityEvent(action string) bool {
	return action == "job-submit" || action == "job-delivered" || action == "job-cancelled"
}

func (a *authorityJournal) apply(v PublicationEvent, stage *publicationState) (bool, error) {
	if a.close.Action != "" || v.Stage < 1 || !GUID(v.Run) || !GUID(v.Invocation) || !sha.MatchString(v.Digest) || v.PriorRun != "" || v.PriorSHA != "" || v.Connector != "mattermost" || v.Source == "" || len(v.Source) > 256 {
		return false, errors.New("invalid report authority event")
	}
	if a.binding != "" && (a.binding != v.Digest || a.source != v.Source) {
		return false, errors.New("report authority binding changed")
	}
	a.binding, a.source = v.Digest, v.Source
	if v.Action == "job-submit" {
		if !GUID(v.Former) || v.Invocation == v.Former || stage.claim != "" && stage.claim != v.Invocation || stage.last != "" {
			return false, errors.New("invalid report successor")
		}
		if old, ok := a.children[v.Run]; ok {
			if old != v {
				return false, errors.New("report successor already dispatched")
			}
			return false, nil
		}
		a.children[v.Run] = v
		return true, nil
	}
	if v.Former != "" && (!GUID(v.Former) || v.Former == v.Invocation) || v.Action == "job-delivered" && (stage.last != "receipt" || stage.result.Run != v.Run || stage.result.Invocation != v.Invocation) {
		return false, errors.New("report closure has no matching delivery")
	}
	if child, ok := a.children[v.Run]; ok && (child.Invocation != v.Invocation || child.Former != v.Former || child.Source != v.Source || child.Connector != v.Connector) {
		return false, errors.New("report closure excluded dispatched successor")
	}
	a.close = v
	return true, nil
}

// CloseAuthority freezes the target, outcome and evidence run together. If a
// positive close was already selected, all observers retry that same choice.
func (p *Publication) CloseAuthority(ctx context.Context, v PublicationEvent) (PublicationEvent, error) {
	var selected PublicationEvent
	if v.Action != "job-delivered" && v.Action != "job-cancelled" {
		return selected, errors.New("invalid report closure")
	}
	err := p.visit(ctx, v, selectAuthorityClose, nil, &selected)
	return selected, err
}

func (p *Publication) AuthorityClose(ctx context.Context) (PublicationEvent, error) {
	var selected PublicationEvent
	err := p.visit(ctx, PublicationEvent{}, readAuthorityClose, nil, &selected)
	return selected, err
}

func (p *Publication) CheckAuthorityStage(ctx context.Context, stage int, invocation string) error {
	return p.visit(ctx, PublicationEvent{Stage: stage, Invocation: invocation}, checkAuthorityStage, nil, nil)
}

// CheckAuthorityDispatch requires the exact intent written by the SDK for the
// original run, including its predecessor, subject binding and service route.
func (p *Publication) CheckAuthorityDispatch(ctx context.Context, event PublicationEvent) error {
	return p.visit(ctx, event, checkAuthorityDispatch, nil, nil)
}

func RecordAuthoritySubmit(ctx context.Context, card Card, stage Stage, event PublicationEvent) error {
	if !stage.Valid(card) || stage.Number != event.Stage || event.Action != "job-submit" {
		return errors.New("invalid report authority dispatch")
	}
	j, err := OpenPublication(card)
	if err != nil {
		return err
	}
	defer func() { _ = j.File.Close() }()
	if stage.Storage != j.Approval.Registration() {
		return errors.New("report authority storage changed")
	}
	return j.Record(ctx, event)
}
