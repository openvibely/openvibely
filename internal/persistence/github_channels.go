package persistence

import (
	"context"

	"github.com/openvibely/openvibely/internal/channel"
)

// GitHubCredential is private to the credential store and GitHub adapter.
type GitHubCredential struct {
	Connection                        channel.Connection
	OriginalRevision                  int64
	Secret                            string `json:"-" remote:"-"`
	AuthorName, AuthorEmail, AppSlug  string
	Default, OriginalPAT, OriginalApp bool
	KeepDefault                       bool // Leave the user preference untouched on unrelated edits.
}

type githubChoiceKey struct{}
type GitHubChoice struct {
	ID, Project, Previous string
	Revision              int64
}

func WithGitHubChoice(ctx context.Context, choice GitHubChoice) context.Context {
	return context.WithValue(ctx, githubChoiceKey{}, choice)
}
func ProjectGitHubChoice(ctx context.Context) GitHubChoice {
	v, _ := ctx.Value(githubChoiceKey{}).(GitHubChoice)
	return v
}
