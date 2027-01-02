package persistence

import (
	"fmt"
	"strings"
)

// ErrGitHubReviewerMismatch denies an individual comment whose author does
// not match the saved sender ID and host. Other project denials stop the batch.
var ErrGitHubReviewerMismatch = fmt.Errorf("github reviewer identity mismatch: %w", ErrProjectDenied)

// NormalizeGitHubLogin trims a GitHub login, strips a leading @ mention marker, and lowercases it for authorization and inbox matching.
func NormalizeGitHubLogin(login string) string {
	normalized := strings.TrimSpace(login)
	normalized = strings.TrimPrefix(normalized, "@")
	normalized = strings.TrimSpace(normalized)
	return strings.ToLower(normalized)
}
