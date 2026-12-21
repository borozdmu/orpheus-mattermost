package service

import (
	"bytes"
	"context"
	"errors"
	"io"

	"github.com/orpheus-agents/orpheus-mattermost/internal/attachments"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/reportjob"
)

type transferFailure struct {
	phase string
	retry string
	cause error
}

func (f *transferFailure) Error() string { return "report transfer " + f.phase }
func (f *transferFailure) Unwrap() error { return f.cause }

func transferAt(phase string, err error) error {
	if err == nil {
		return nil
	}
	return &transferFailure{phase: phase, cause: err}
}

func transferClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, orpheus.ErrSourceReadUnavailable):
		return "source-unavailable"
	case temporaryReportError(err):
		return "temporarily-unavailable"
	default:
		return "unconfirmed"
	}
}

// The attempt record is written only by the caller owning the check. A negative
// record is issued synchronously before this caller could have sent anything.
func (x *reportRequest) beforeTransfer(ctx context.Context, action, sha string) error {
	if err := x.recordPublication(ctx, action+"-check", sha); err != nil {
		return err
	}
	checkErr := x.permit(ctx, sha, action)
	if checkErr == nil {
		if err := x.recordPublication(ctx, action, sha); err != nil {
			return err
		}
		// The journal fsync may wait. Check the still-live route and signed binding
		// again before handing the file or post to the external client.
		checkErr = transferAt("origin-route", x.current(ctx))
		if checkErr == nil && x.assignment.ReportJob != nil {
			checkErr = transferAt("recipients", x.e.reportDeliveryRoute(ctx, x.env, x.assignment))
		}
	}
	if checkErr == nil {
		return nil
	}
	detail, ok := errors.AsType[*transferFailure](checkErr)
	if !ok || ctx.Err() != nil || errors.Is(checkErr, context.Canceled) || !temporaryReportError(checkErr) {
		return checkErr
	}
	if err := x.recordPublication(ctx, action+"-not-started", sha); err != nil {
		return err
	}
	retry := "upload-not-started"
	if action == "publish" {
		retry = "upload-confirmed"
	}
	return &transferFailure{phase: detail.phase, retry: retry, cause: checkErr}
}

// A read-only native lookup may fail before the normal checks begin. Reopen
// the durable result under the same lock: a previous unknown Upload/Create
// will make PrepareResult refuse even when this particular lookup sent nothing.
func (x *reportRequest) lookupFailure(ctx context.Context, sha, phase string, cause error) error {
	if f, typed := errors.AsType[*transferFailure](cause); typed {
		if f.retry != "" {
			return cause
		}
		phase = f.phase
	}
	failure := transferAt(phase, cause)
	if ctx.Err() != nil || errors.Is(cause, context.Canceled) || !temporaryReportError(cause) {
		return failure
	}
	j, err := x.transferJournal()
	if err != nil {
		return failure
	}
	defer func() { _ = j.File.Close() }()
	file, err := j.PrepareResult(ctx, x.fileEvent("result", sha))
	if err != nil {
		return failure
	}
	action, reason := "upload", "upload-not-started"
	if file.File != "" {
		action, reason = "publish", "upload-confirmed"
	}
	if j.Record(ctx, x.fileEvent(action+"-check", sha)) != nil || j.Record(ctx, x.fileEvent(action+"-not-started", sha)) != nil {
		return failure
	}
	return &transferFailure{phase: phase, retry: reason, cause: cause}
}

func (x *reportRequest) uploadFile(ctx context.Context, name string, data []byte, sha string) (mattermost.FileInfo, error) {
	var empty mattermost.FileInfo
	j, err := x.transferJournal()
	if err != nil {
		return empty, err
	}
	defer func() { _ = j.File.Close() }()
	prev, err := j.PrepareResult(ctx, x.fileEvent("result", sha))
	if err != nil {
		return empty, err
	}
	if prev.File != "" {
		if prev.Name != name || prev.Size != int64(len(data)) {
			return empty, errReportBinding
		}
		info, _, err := x.readConfirmedFile(ctx, prev)
		if err != nil {
			return empty, x.lookupFailure(ctx, sha, "confirmed-file", err)
		}
		return info, nil
	}
	sink, ok := x.e.MM.(interface {
		Upload(context.Context, string, string, io.Reader) (mattermost.FileInfo, error)
	})
	if !ok {
		return empty, errors.New("upload unavailable")
	}
	if err = x.beforeTransfer(ctx, "upload", sha); err != nil {
		return empty, err
	}
	info, err := sink.Upload(ctx, x.env.Channel, name, bytes.NewReader(data))
	if err != nil {
		return empty, transferAt("native-upload", err)
	}
	if !config.ValidID(info.ID) || info.PostID != "" || info.UserID != x.e.Bot.ID || info.Name != name || info.Size != int64(len(data)) {
		return empty, errors.New("unexpected report upload")
	}
	record := x.fileEvent("uploaded", sha)
	record.File, record.Name, record.Size = info.ID, info.Name, info.Size
	if err = j.Record(ctx, record); err != nil {
		return empty, err
	}
	return info, nil
}

func (x *reportRequest) readConfirmedFile(ctx context.Context, prev reportjob.PublicationEvent) (mattermost.FileInfo, []byte, error) {
	var zero mattermost.FileInfo
	info, err := x.e.MM.File(ctx, prev.File)
	if err != nil {
		return zero, nil, err
	}
	if info.ID != prev.File || info.PostID != "" || info.UserID != x.e.Bot.ID || info.Name != prev.Name || info.Size != prev.Size {
		return zero, nil, errReportBinding
	}
	if err = x.permit(ctx, prev.Digest, "restore"); err != nil {
		return zero, nil, err
	}
	src, ok := x.e.MM.(interface {
		Download(context.Context, string, int64) ([]byte, error)
	})
	if !ok {
		return zero, nil, errReportBinding
	}
	data, err := src.Download(ctx, prev.File, prev.Size)
	if err != nil {
		return zero, nil, err
	}
	if int64(len(data)) != prev.Size || attachments.Hash(data) != prev.Digest {
		return zero, nil, errReportBinding
	}
	if err = x.permit(ctx, prev.Digest, "restore"); err != nil {
		return zero, nil, err
	}
	return info, data, nil
}

func (x *reportRequest) storedResult(ctx context.Context) ([]byte, error) {
	s := x.env.Report
	if s.StoredName == "" || x.assignment.ReportJob == nil {
		return nil, errReportBinding
	}
	j, err := x.transferJournal()
	if err != nil {
		return nil, err
	}
	defer func() { _ = j.File.Close() }()
	file, err := j.CarriedFile(ctx, x.fileEvent("open", x.assignment.Confirmation.Digest))
	if err != nil {
		return nil, err
	}
	if file.Name != s.StoredName || file.File != s.StoredFileID || file.Digest != s.StoppedResultSHA || file.Run != s.RetryRun {
		return nil, errReportBinding
	}
	_, data, err := x.readConfirmedFile(ctx, file)
	return data, err
}
