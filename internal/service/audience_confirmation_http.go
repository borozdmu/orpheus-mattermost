package service

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus/agentcontract"
)

// Core allows 60 seconds for a current witness. Keep the roster read and the
// response inside that limit, independently of the listener's 10-second default.
const audienceReadBudget = 50 * time.Second

type confirmationLogKey struct{}
type confirmationLog struct{ reason, invocation string }

func audienceConfirmationHandler(logger *slog.Logger, confirm, reportStage func(context.Context, agentcontract.Assignment) error) http.Handler {
	// The shared handler authenticates the request, checks the assignment
	// signature and age, and only then invokes this live membership check.
	guard := func(check func(context.Context, agentcontract.Assignment) error) func(context.Context, agentcontract.Assignment) error {
		return func(ctx context.Context, a agentcontract.Assignment) error {
			if check == nil {
				return errReportBinding
			}
			event := ctx.Value(confirmationLogKey{}).(*confirmationLog)
			event.invocation = a.InvocationID.String()
			err := check(ctx, a)
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			if err == nil {
				if err := a.Verify(os.Getenv("ORPHEUS_AUDIENCE_SECRET"), time.Now()); err != nil {
					event.reason = "assignment_unconfirmed"
					return err
				}
			}
			event.reason = audienceCheckResult(err)
			return err
		}
	}
	// Keep the replay cache for the lifetime of the listener, across requests.
	checked := guard(confirm)
	handler := agentcontract.ConnectorHandlerWithScheduledText(func() string { return os.Getenv("ORPHEUS_AUDIENCE_SECRET") }, checked, guard(reportStage), nil, enrollOccurrence, func(ctx context.Context, cfg agentcontract.OccurrenceWitnessConfig, a agentcontract.Assignment) error {
		if a.Delivery.Source != cfg.Source || a.ScheduledText == nil || cfg.WorkspaceID != a.ScheduledText.WorkspaceID {
			return errScheduleUnconfirmed
		}
		if err := checked(ctx, a); err != nil {
			return err
		}
		// Directory and Mattermost observations may have crossed a rotation.
		current, err := enrollOccurrence(ctx, agentcontract.OccurrenceWitnessProof{
			KeyID: cfg.KeyID, ScheduleID: a.ScheduledText.ScheduleID, OccurrenceID: a.ScheduledText.OccurrenceID,
		})
		if err != nil || current != cfg {
			ctx.Value(confirmationLogKey{}).(*confirmationLog).reason = "assignment_unconfirmed"
			return errScheduleUnconfirmed
		}
		return nil
	})
	// Delivery has a distinct authenticated request and response. The
	// regular guard must continue to enforce freshness for new admission.
	handler = agentcontract.MattermostReplyDeliveryHandler(func() string { return os.Getenv("ORPHEUS_AUDIENCE_SECRET") }, func(ctx context.Context, a agentcontract.Assignment, b agentcontract.ReplyDelivery) error {
		if confirm == nil || a.MattermostReply == nil {
			return errReplyUnconfirmed
		}
		err := confirm(context.WithValue(ctx, replyDeliveryKey{}, b), a)
		if event, ok := ctx.Value(confirmationLogKey{}).(*confirmationLog); ok {
			event.reason = audienceCheckResult(err)
		}
		return err
	}, handler)
	return withDirectoryProbe(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), audienceReadBudget)
		defer cancel()
		deadline, _ := ctx.Deadline()
		controller := http.NewResponseController(w)
		event := &confirmationLog{reason: "request_unconfirmed"}
		ctx = context.WithValue(ctx, confirmationLogKey{}, event)
		defer func() {
			elapsed := time.Since(start)
			if logger != nil && (event.reason != "confirmed" || elapsed >= 5*time.Second) {
				logger.Info("audience confirmation", "result", event.reason, "duration_ms", elapsed.Milliseconds(), "invocation_id", event.invocation)
			}
		}()
		if err := controller.SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
			event.reason = "deadline_unavailable"
			http.Error(w, "audience unconfirmed", http.StatusServiceUnavailable)
			return
		}
		if err := controller.SetWriteDeadline(deadline.Add(3 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			event.reason = "deadline_unavailable"
			http.Error(w, "audience unconfirmed", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r.WithContext(ctx))
	}))
}

func audienceCheckResult(err error) string {
	if err == nil {
		return "confirmed"
	}
	if errors.Is(err, context.Canceled) {
		return "lookup_cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "lookup_timeout"
	}
	if failure, ok := errors.AsType[net.Error](err); ok {
		if failure.Timeout() {
			return "lookup_timeout"
		}
		return "lookup_unavailable"
	}
	if status := mattermost.Status(err); status == http.StatusTooManyRequests || status >= 500 {
		return "lookup_unavailable"
	}
	if denial, ok := errors.AsType[*audienceDenial](err); ok && denial.code == channelUnavailable {
		return "roster_unconfirmed"
	}
	return "audience_unconfirmed"
}
