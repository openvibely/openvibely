package remote

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence"
)

func TestProviderNameConflictRoundTrip(t *testing.T) {
	for _, original := range []error{persistence.ErrProviderNameConflict, fmt.Errorf("attach provider: %w", persistence.ErrProviderNameConflict)} {
		code, message := errorCode(original)
		data, err := json.Marshal(Result{Code: code, Error: message})
		if err != nil {
			t.Fatal(err)
		}
		var response Result
		if err := json.Unmarshal(data, &response); err != nil {
			t.Fatal(err)
		}
		received := resultError(response)
		if !errors.Is(received, persistence.ErrProviderNameConflict) {
			t.Fatalf("conflict identity lost during transport: %v", received)
		}
		if received.Error() != "Choose a distinct connection name" {
			t.Fatalf("unexpected validation message: %v", received)
		}
	}
}

func TestGitHubReviewerMismatchRoundTrip(t *testing.T) {
	for _, original := range []error{persistence.ErrGitHubReviewerMismatch, persistence.ErrProjectDenied} {
		code, message := errorCode(original)
		received := resultError(Result{Code: code, Error: message})
		if received != original || !errors.Is(received, persistence.ErrProjectDenied) {
			t.Fatalf("unexpected denial after transport: %v became %v", original, received)
		}
	}
}
