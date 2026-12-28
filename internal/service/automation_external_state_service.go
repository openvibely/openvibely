package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type AutomationPullRequestProvider interface {
	ResolveRepo(ctx context.Context, repoURL, repoPath string) (*GitHubRepoRef, error)
	GetPullRequest(ctx context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error)
}

type AutomationExternalStateService struct {
	automations persistence.AutomationStore
	pulls       persistence.TaskPullRequestStore
	projects    persistence.ProjectStore
	github      AutomationPullRequestProvider
}

func NewAutomationExternalStateService(automations persistence.AutomationStore, pulls persistence.TaskPullRequestStore, projects persistence.ProjectStore, github AutomationPullRequestProvider) *AutomationExternalStateService {
	return &AutomationExternalStateService{automations: automations, pulls: pulls, projects: projects, github: github}
}

func (s *AutomationExternalStateService) Refresh(ctx context.Context, projectID, automationID string, now time.Time) (models.AutomationExternalState, error) {
	if s == nil || s.automations == nil || s.pulls == nil || s.projects == nil || s.github == nil {
		return models.AutomationExternalState{}, errors.New("automation external refresh is unavailable")
	}
	exists, err := s.automations.Exists(ctx, projectID, automationID)
	if err != nil {
		return models.AutomationExternalState{}, err
	}
	if !exists {
		return models.AutomationExternalState{}, errors.New("automation not found")
	}
	return s.refreshAfterValidation(ctx, projectID, automationID, now)
}

func (s *AutomationExternalStateService) refreshAfterValidation(ctx context.Context, projectID, automationID string, now time.Time) (models.AutomationExternalState, error) {
	pulls, err := s.automations.ListAutomationPullRequests(ctx, projectID, automationID, 20)
	if err != nil {
		return models.AutomationExternalState{}, err
	}
	if len(pulls) == 0 {
		return models.AutomationExternalState{}, nil
	}
	project, err := s.projects.GetByID(ctx, projectID)
	if err != nil {
		return models.AutomationExternalState{}, err
	}
	if project == nil {
		return models.AutomationExternalState{}, errors.New("project not found")
	}

	repoRef, err := resolveAutomationProjectGitHubRepository(ctx, s.github, project)
	if err != nil {
		return models.AutomationExternalState{}, err
	}
	if repoRef == nil {
		return models.AutomationExternalState{}, errors.New("project GitHub repository is unavailable")
	}
	fullName := strings.Trim(strings.TrimSpace(repoRef.FullName), "/")
	if fullName == "" {
		fullName = strings.Trim(strings.TrimSpace(repoRef.Owner), "/") + "/" + strings.Trim(strings.TrimSpace(repoRef.Name), "/")
	}
	if fullName == "/" {
		return models.AutomationExternalState{}, errors.New("project GitHub repository identity is unavailable")
	}

	cacheCutoff := now.UTC().Add(-automationExternalRefreshCache)
	for i := range pulls {
		pull := &pulls[i]
		targetRepo, targetErr := TaskPullRequestTarget(pull.PRURL, pull.PRNumber, repoRef)
		if targetErr != nil {
			return models.AutomationExternalState{}, targetErr
		}
		resourceID := githubPullRequestResourceID(targetRepo, pull.PRNumber)
		// Older activities stored a local row ID. Only canonical GitHub resources
		// identify a workflow PR independently of the task's latest link.
		differentPR := strings.HasPrefix(pull.ResourceID, "github:") && !strings.EqualFold(resourceID, pull.ResourceID)
		stale := pull.UpdatedAt.UTC().Before(cacheCutoff)
		number, state := pull.PRNumber, pull.PRState
		if differentPR {
			if !stale {
				continue // The cached state belongs to the manual PR.
			}
			targetRepo, number, err = automationPullRequestTarget(pull.ResourceID, repoRef)
			if err != nil {
				return models.AutomationExternalState{}, err
			}
			resourceID = pull.ResourceID
		}
		if stale {
			live, getErr := s.github.GetPullRequest(ctx, targetRepo, number)
			if getErr != nil {
				return models.AutomationExternalState{}, getErr
			}
			if live == nil || live.Number != number {
				return models.AutomationExternalState{}, fmt.Errorf("GitHub pull request %d was not returned", number)
			}
			state = strings.ToLower(strings.TrimSpace(live.State))
			if live.Merged {
				state = "merged"
			}
			if !differentPR {
				updated, err := s.pulls.RefreshStateIfCurrent(ctx, automationID, *pull, state, strings.TrimSpace(live.URL))
				if err != nil {
					return models.AutomationExternalState{}, err
				}
				if !updated {
					continue // Another publication changed the task link or review.
				}
			}
		}
		if err := s.reconcilePullRequestState(ctx, projectID, automationID, pull, resourceID, state); err != nil {
			return models.AutomationExternalState{}, err
		}
		if differentPR {
			if err := s.pulls.MarkAutomationRefreshed(ctx, automationID, *pull); err != nil {
				return models.AutomationExternalState{}, err
			}
		}
	}
	state, err := s.automations.AutomationExternalState(ctx, projectID, automationID, now.UTC().Add(-persistence.AutomationExternalStaleAfter))
	if err != nil {
		return models.AutomationExternalState{}, err
	}
	if _, err := s.automations.RecomputeAutomationHealth(ctx, projectID, automationID, now); err != nil {
		return models.AutomationExternalState{}, err
	}
	return state, nil
}

func automationPullRequestTarget(resourceID string, source *GitHubRepoRef) (*GitHubRepoRef, int, error) {
	parts := strings.Split(resourceID, ":")
	if len(parts) != 4 || parts[0] != "github" || parts[2] != "pull" {
		return nil, 0, errors.New("invalid workflow pull request reference")
	}
	number, err := strconv.Atoi(parts[3])
	if err != nil || number <= 0 {
		return nil, 0, errors.New("invalid workflow pull request number")
	}
	host, err := githubRepositoryWebHost(source)
	if err != nil {
		return nil, 0, err
	}
	repo, err := TaskPullRequestTarget(fmt.Sprintf("https://%s/%s/pull/%d", host, parts[1], number), number, source)
	return repo, number, err
}

func (s *AutomationExternalStateService) reconcilePullRequestState(ctx context.Context, projectID, automationID string, pull *models.AutomationPullRequest, resourceID, state string) error {
	state = strings.ToLower(strings.TrimSpace(state))
	if state != "merged" && state != "closed" {
		return nil
	}
	automationContext, err := s.automations.BindingsForActivityResource(ctx, projectID, automationID, "pull_request", resourceID)
	if err != nil {
		return err
	}
	for _, sourceBinding := range automationContext.Bindings {
		review, err := s.automations.GetConnectedNodeByRole(ctx, projectID, automationID, sourceBinding.VersionID, sourceBinding.NodeID, "pull_request_review", true)
		if err != nil {
			return err
		}
		if review == nil {
			continue
		}
		binding := sourceBinding
		binding.NodeID = review.ID
		event := persistence.AutomationProjectionEvent{
			Context: automationContext, Binding: binding, ExpectedReviewKey: pull.ReviewKey,
			ActivityKey: resourceID + ":state:" + state, ActivityType: "pull_request_state",
			Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: pull.TaskID}, {ResourceType: "pull_request", ResourceID: resourceID}},
			EventKey:  resourceID + ":state:" + state, FromNodeID: review.ID,
		}
		if state == "merged" {
			completed, nodeErr := s.automations.GetConnectedNodeByRole(ctx, projectID, automationID, sourceBinding.VersionID, review.ID, "completed", true)
			if nodeErr != nil {
				return nodeErr
			}
			if completed == nil {
				continue
			}
			event.ActivityStatus = models.AutomationActivityCompleted
			event.ToNodeID = completed.ID
			event.Transition = models.AutomationTransitionCompleted
		} else {
			event.ActivityStatus = models.AutomationActivityFailed
			event.ToNodeID = review.ID
			event.Transition = models.AutomationTransitionFailed
		}
		if _, _, err := s.automations.RecordProjectionEvent(ctx, event); err != nil {
			return err
		}
	}
	return nil
}
