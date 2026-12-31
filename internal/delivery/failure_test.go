package delivery

import (
	"testing"

	"github.com/orpheus-agents/orpheus-mattermost/internal/conversation"
)

func TestFailureQuotesErrorMessage(t *testing.T) {
	for _, tc := range []struct {
		name, status, stop, message, want string
	}{
		{"capacity", "failed", "", "Selected model is at capacity. Please try a different model.", "Run failed (example_failure).\n\n> Selected model is at capacity. Please try a different model."},
		{"multiline", "failed", "", "Ошибка модели\n\nTry again.", "Run failed (example_failure).\n\n> Ошибка модели\n> \n> Try again."},
		{"line endings", "failed", "", " First\r\nSecond\rThird\n ", "Run failed (example_failure).\n\n> First\n> Second\n> Third"},
		{"empty", "failed", "", "", "Run failed (example_failure)."},
		{"whitespace", "failed", "", " \t\n", "Run failed (example_failure)."},
		{"cancelled", "cancelled", "", "ignored", "Run cancelled."},
		{"token limit", "cancelled", "token_limit", "ignored", "Token limit reached. Start a new thread to continue."},
		{"completed", "completed", "", "ignored", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := conversation.Run{Status: tc.status, StopReason: tc.stop, Error: "example_failure", ErrorMessage: tc.message}
			if got := Failure(run, conversation.Render{Version: 4}); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	for version := 1; version <= 3; version++ {
		run := conversation.Run{Status: "failed", Error: "example_failure", ErrorMessage: "Selected model is at capacity."}
		if got := Failure(run, conversation.Render{Version: version}); got != "Run failed (example_failure)." {
			t.Fatalf("renderer %d changed persisted notice: %q", version, got)
		}
	}
}

func TestHarnessFailureNotice(t *testing.T) {
	for version := 1; version <= 4; version++ {
		for _, message := range []string{"", " \t\n", "Example model gateway 503\r\ntrace=NOTICE_TEST_38_X7"} {
			run := conversation.Run{Status: "failed", Error: "harness_failed", ErrorMessage: message}
			if got := Failure(run, conversation.Render{Version: version}); got != "При подготовке ответа произошёл сбой." {
				t.Errorf("renderer %d: unexpected notice %q", version, got)
			}
		}
	}
}
