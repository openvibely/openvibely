package service

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
)

func (s *GitHubService) SetChannelMessageRouter(r *ChannelMessageRouter) { s.channelRouter = r }

// A managed GitHub operation must use the selected installation's adapter. It
// must never borrow the singleton token, retry policy or default API host.
func (s *GitHubService) managedOperation(ctx context.Context, repo *GitHubRepoRef, op, method string, input, output any) (bool, error) {
	r := s.channelRouter
	if r == nil || r.connections == nil || repo == nil {
		return false, nil
	}
	if repo.ProjectID == "" {
		return true, channel.ErrUnavailable
	}
	o, err := r.connections.Resolve(ctx, repo.ProjectID, "github", "")
	if err != nil {
		return true, err
	}
	if o.Assignment == 0 {
		return false, nil
	}
	host, err := githubRepositoryWebHost(repo)
	if err != nil || !strings.EqualFold(host, o.Scope) || repo.Name == "" || repo.Owner == "" || !strings.EqualFold(repo.FullName, repo.Owner+"/"+repo.Name) {
		return true, channel.ErrUnavailable
	}
	p, _ := models.PrincipalFromContext(ctx)
	o.Principal = p.UserID
	if o.Principal == "" && r.authOff {
		o.Principal = models.BootstrapUserID
	}
	body, err := json.Marshal(input)
	if err != nil {
		return true, err
	}
	a := channel.Action{Origin: o, Operation: op, Kind: "repository", Target: strings.ToLower(host + "/" + repo.FullName), Subject: method, Body: string(body)}
	if err := checkTaskGitGrant(ctx); err != nil {
		return true, err
	}
	result := r.sendBound(ctx, a, nil)
	if result.PendingReview {
		return true, channel.ErrReview
	}
	if !result.OK {
		return true, channel.ErrUnavailable
	}
	if output != nil {
		return true, json.Unmarshal(result.Data, output)
	}
	return true, nil
}
