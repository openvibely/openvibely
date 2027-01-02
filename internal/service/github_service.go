package service

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/httpclient"
	"github.com/openvibely/openvibely/internal/httpretry"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/pkg/gitidentity"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

const (
	GitHubSettingAppID           = "github_app_id"
	GitHubSettingAppSlug         = "github_app_slug"
	GitHubSettingAppPrivateKey   = "github_app_private_key"
	GitHubSettingAuthMode        = "github_auth_mode"
	GitHubSettingPAT             = "github_pat"
	GitHubSettingPATUserLogin    = "github_pat_user_login"
	GitHubSettingProjectRepoRoot = "project_repo_root"
	GitHubSettingAPIEndpoint     = "github_api_endpoint"

	GitHubAuthModePAT = "pat"
	GitHubAuthModeApp = "app"

	githubSettingInstallationID = "github_app_installation_id"
	githubSettingAccountLogin   = "github_app_account_login"
	githubSettingAccountType    = "github_app_account_type"
	githubSettingConnectedAt    = "github_app_connected_at"
	githubAPIAcceptHeaderValue  = "application/vnd.github+json"
	githubAPIVersionHeaderValue = "2022-11-28"
	defaultGitHubAPIBaseURL     = "https://api.github.com"
	defaultGitHubWebBaseURL     = "https://github.com"
)

var errGitHubRedirectNotAllowed = errors.New("github redirects are not allowed")

type GitHubConnectionStatus struct {
	PersonalStatus string
	Configured     bool
	Connected      bool
	AuthMode       string
	InstallationID string
	AccountLogin   string
	AccountType    string
	HasPAT         bool
	AppConfigured  bool
}

// Automation configuration depends on credential presence, independent of live API health.
func (s GitHubConnectionStatus) authConfigured() bool {
	return s.Configured && (s.Connected || s.AuthMode == GitHubAuthModePAT && s.HasPAT)
}

type GitHubRepoRef struct {
	ConnectionID string `json:"-"`
	ProjectID    string `json:"-"`
	Owner        string
	Name         string
	FullName     string
	CloneURL     string
	HTMLURL      string
	APIBaseURL   string
}

type GitHubPullRequest struct {
	BaseRef          string
	Number           int
	URL              string
	Body             string `json:"-"`
	State            string
	Merged           bool
	HeadRef          string
	HeadRepoFullName string
	HeadSHA          string
}

type GitHubIssue struct {
	Number                        int
	URL                           string
	Title                         string
	Body                          string
	State                         string
	UserLogin                     string
	Assignees                     []string
	assigneeIDs                   map[string]int64 // Lowercase login to ID, only for local authorization.
	Labels                        []string
	CompleteForTaskCreation       bool `json:"complete_for_task_creation,omitempty"`
	TaskCreationCompletenessKnown bool `json:"-"`
}

type GitHubIssueWithPullRequest struct {
	Issue       GitHubIssue
	PullRequest GitHubPullRequest
}

type GitHubPullRequestFeedback struct {
	AuthorUserID int64     `json:"author_user_id"`
	Kind         string    `json:"kind"`
	ID           string    `json:"id"`
	NodeID       string    `json:"node_id"`
	AuthorLogin  string    `json:"author_login"`
	AuthorType   string    `json:"author_type,omitempty"`
	Body         string    `json:"body"`
	URL          string    `json:"url"`
	State        string    `json:"state,omitempty"`
	Path         string    `json:"path,omitempty"`
	Line         int       `json:"line,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

type GitHubAuthenticatedUser struct {
	Login  string `json:"login"`
	Source string `json:"source"`
}

const (
	GitHubLabelSuggestion     = "suggestion"
	GitHubLabelApproved       = "approved"
	GitHubLabelInProgress     = "in-progress"
	GitHubLabelTaskCreated    = "task-created"
	GitHubLabelPROpened       = "pr-opened"
	GitHubLabelBlocked        = "blocked"
	GitHubLabelNeedsHuman     = "needs-human"
	GitHubLabelDone           = "done"
	GitHubLabelDuplicate      = "duplicate"
	GitHubLabelBug            = "bug"
	GitHubLabelFeature        = "feature"
	GitHubLabelPerformance    = "performance"
	GitHubLabelDuplication    = "duplication"
	GitHubLabelSecurityReview = "security-review"
)

var DefaultGitHubSDLCLabels = []string{
	GitHubLabelSuggestion,
	GitHubLabelApproved,
	GitHubLabelInProgress,
	GitHubLabelTaskCreated,
	GitHubLabelPROpened,
	GitHubLabelBlocked,
	GitHubLabelNeedsHuman,
	GitHubLabelDone,
	GitHubLabelDuplicate,
	GitHubLabelBug,
	GitHubLabelFeature,
	GitHubLabelPerformance,
	GitHubLabelDuplication,
	GitHubLabelSecurityReview,
}

type GitHubCreatePullRequestRequest struct {
	HeadRepo string
	Title    string
	Body     string
	Head     string
	Base     string
	Draft    bool
}

var errRemotePRChanged = errors.New("Remote PR branch changed. Review and incorporate its changes before publishing.")

var errRemoteBranchExists = errors.New("This branch already exists on GitHub. Review its changes before publishing manually.")

type GitHubPublishBranchRequest struct {
	AllowMissingBranch   bool   // A closed PR may have had its branch deleted after merge.
	RequireNewBranch     bool   // First automatic publication without a recorded remote head.
	ExpectedHeadSHA      string // When set, never rebuild a publication on a different remote head.
	PreserveLocalHistory bool   // Publish the actual task commits rather than rebuilding a remote tree.
	AllowSnapshot        bool   // Same-repository dirty edits and legacy API-created branches.
	LocalBaseBranch      string // Local diff baseline, independent of the remote PR target.
	RepoPath             string
	WorktreePath         string
	Branch               string
	BaseBranch           string
	CommitMessage        string
	CommitterName        string
	CommitterEmail       string
}

type GitHubPublishedCommitStats struct {
	Insertions   int
	Deletions    int
	FilesChanged int
	ChangedFiles []string
}

type GitHubPublishBranchResult struct {
	HeadSHA       string
	CreatedCommit bool
	ParentSHA     string
	CommitStats   *GitHubPublishedCommitStats
}

type GitHubReplaceBranchHeadRequest struct {
	WorktreePath string
	Branch       string
	ExpectedHead string
}

type githubBranchChange struct {
	Path    string
	Content []byte
	Mode    string
	Delete  bool
}

type GitHubCreateIssueRequest struct {
	EnsureLabels bool `json:",omitempty"`
	Title        string
	Body         string
	Labels       []string
	Assignees    []string
}

type runGitFunc func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error)

type githubAppConfig struct {
	AppID           string
	AppSlug         string
	AppPrivateKey   string
	ProjectRepoRoot string
}

type GitHubService struct {
	healthMu                sync.Mutex
	personalHealth          map[personalGitHubOwner]personalGitHubHealth
	channelRouter           *ChannelMessageRouter
	gitRuntime              *gitidentity.Runtime
	gitRunIdentities        persistence.RunIdentityStore
	personalConnections     persistence.GitHubConnectionStore
	credentialOrganizations persistence.OrganizationStore
	credentialAuthOff       bool
	projectCloneLocks       sync.Map // project ID -> *semaphore.Weighted
	settingsRepo            persistence.SettingsStore
	appID                   string
	appSlug                 string
	appPrivateKey           string
	projectRepoRoot         string
	httpClient              *http.Client
	retryPolicy             httpretry.Policy
	apiBaseURL              string
	webBaseURL              string
	runGit                  runGitFunc
	nowFn                   func() time.Time
}

// SetGitRuntime configures wrapper storage before serving requests.
func (s *GitHubService) SetGitRuntime(runtime *gitidentity.Runtime) { s.gitRuntime = runtime }

// SetCredentialAuthorization enables fresh identity checks on connection lifecycle calls.
// Configure once before serving requests.
func (s *GitHubService) SetCredentialAuthorization(organizations persistence.OrganizationStore, authOff bool) {
	s.credentialOrganizations, s.credentialAuthOff = organizations, authOff
}

func NewGitHubService(settingsRepo persistence.SettingsStore, appID, appSlug, appPrivateKey, projectRepoRoot string) *GitHubService {
	client := httpclient.New(httpclient.GitHubTimeout)
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return errGitHubRedirectNotAllowed }
	return &GitHubService{
		settingsRepo:    settingsRepo,
		appID:           strings.TrimSpace(appID),
		appSlug:         strings.TrimSpace(appSlug),
		appPrivateKey:   strings.TrimSpace(appPrivateKey),
		projectRepoRoot: strings.TrimSpace(projectRepoRoot),
		httpClient:      client,
		retryPolicy:     httpretry.DefaultPolicy(),
		apiBaseURL:      defaultGitHubAPIBaseURL,
		webBaseURL:      defaultGitHubWebBaseURL,
		runGit:          defaultRunGit,
		nowFn:           time.Now,
	}
}

func defaultRunGit(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	cmd := gitidentity.Command(ctx, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env, extraEnv...)
	var envErr error
	cmd.Env, envErr = gitidentity.CommandEnvironment(ctx, cmd.Env, args)
	if envErr != nil {
		return nil, envErr
	}
	if !gitidentity.Configured(ctx) {
		cmd.Env = ensureGitSSLConfig(cmd.Env)
	}
	if len(args) > 0 && args[0] == "status" {
		cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0")
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return out, fmt.Errorf("git %s failed: %w: %s", strings.Join(args, " "), err, msg)
		}
		return out, fmt.Errorf("git %s failed: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

// ensureGitSSLConfig ensures git has proper SSL/TLS certificate configuration
// by finding the system CA bundle or using GIT_SSL_CAINFO if already set.
func ensureGitSSLConfig(env []string) []string {
	// Check if SSL cert config is already provided
	for _, e := range env {
		if strings.HasPrefix(e, "GIT_SSL_CAINFO=") || strings.HasPrefix(e, "SSL_CERT_FILE=") || strings.HasPrefix(e, "GIT_SSL_NO_VERIFY=") {
			return env // already configured
		}
	}

	// Try to find system CA bundle
	caBundlePaths := []string{
		"/etc/ssl/certs/ca-certificates.crt",     // Debian/Ubuntu/Alpine
		"/etc/pki/tls/certs/ca-bundle.crt",       // RHEL/CentOS
		"/etc/ssl/ca-bundle.pem",                 // OpenSUSE
		"/etc/ssl/cert.pem",                      // OpenBSD (if it exists)
		"/usr/local/share/certs/ca-root-nss.crt", // FreeBSD
	}

	for _, path := range caBundlePaths {
		if _, err := os.Stat(path); err == nil {
			return append(env, "GIT_SSL_CAINFO="+path)
		}
	}

	// No CA bundle found - as a last resort, check if system git has a working config
	// by reading git config http.sslCAInfo
	cmd := exec.Command("git", "config", "--get", "http.sslCAInfo")
	if out, err := cmd.Output(); err == nil {
		if caPath := strings.TrimSpace(string(out)); caPath != "" {
			if _, err := os.Stat(caPath); err == nil {
				return append(env, "GIT_SSL_CAINFO="+caPath)
			}
		}
	}

	// If we still haven't found a CA bundle, check if GIT_SSL_NO_VERIFY is set in the process environment
	if os.Getenv("GIT_SSL_NO_VERIFY") != "" {
		return append(env, "GIT_SSL_NO_VERIFY="+os.Getenv("GIT_SSL_NO_VERIFY"))
	}

	// Last resort: disable SSL verification to prevent clone failures
	// This is not ideal for security but prevents the service from being unusable
	// Log a warning so admins know to configure proper certificates
	applog.Infof("WARNING: No valid SSL CA bundle found for Git HTTPS operations. Disabling SSL verification. Set GIT_SSL_CAINFO or GIT_SSL_NO_VERIFY environment variable to configure explicitly.")
	return append(env, "GIT_SSL_NO_VERIFY=true")
}

func (s *GitHubService) GetConnectionStatus(ctx context.Context) (GitHubConnectionStatus, error) {
	appCfg, err := s.getAppConfig(ctx)
	if err != nil {
		return GitHubConnectionStatus{}, err
	}
	mode, err := s.resolveAuthMode(ctx, appCfg)
	if err != nil {
		return GitHubConnectionStatus{}, err
	}
	status := GitHubConnectionStatus{AuthMode: mode, AppConfigured: appCfg.isConfigured()}
	if mode == GitHubAuthModePAT {
		if s.personalConnections != nil {
			c, err := s.PersonalConnection(ctx)
			if err != nil {
				return status, err
			}
			status.PersonalStatus = s.personalStatus(ctx, c)
			status.Connected = status.PersonalStatus == ""
			if c != nil {
				status.HasPAT = c.PAT != ""
				status.Configured = status.HasPAT
				status.AccountLogin = c.Login
				status.AccountType = "User"
			}
			return status, nil
		}
		pat, err := s.getPAT(ctx)
		if err != nil {
			return status, err
		}
		status.HasPAT = strings.TrimSpace(pat) != ""
		status.Configured = status.HasPAT
		status.Connected = status.HasPAT
		if s.settingsRepo != nil {
			patLogin, _ := s.settingsRepo.Get(ctx, GitHubSettingPATUserLogin)
			status.AccountLogin = strings.TrimSpace(patLogin)
			if status.AccountLogin != "" {
				status.AccountType = "User"
			}
		}
		return status, nil
	}
	status.Configured = appCfg.isConfigured()
	if s.settingsRepo == nil {
		return status, nil
	}

	installationID, err := s.installationID(ctx)
	if err != nil {
		return status, err
	}
	accountLogin, _ := s.settingsRepo.Get(ctx, githubSettingAccountLogin)
	accountType, _ := s.settingsRepo.Get(ctx, githubSettingAccountType)

	status.InstallationID = installationID
	status.AccountLogin = accountLogin
	status.AccountType = accountType
	status.Connected = strings.TrimSpace(installationID) != ""
	return status, nil
}

func (s *GitHubService) ConnectURL(ctx context.Context) (string, error) {
	ctx, accessErr := credentialPrincipalContext(ctx, s.credentialOrganizations, s.credentialAuthOff)
	if accessErr != nil {
		return "", accessErr
	}
	appCfg, err := s.getAppConfig(ctx)
	if err != nil {
		return "", err
	}
	mode, err := s.resolveAuthMode(ctx, appCfg)
	if err != nil {
		return "", err
	}
	if mode != GitHubAuthModeApp {
		return "", fmt.Errorf("github app connect is available only in Advanced mode")
	}
	if !appCfg.isConfigured() {
		return "", fmt.Errorf("github app is not configured")
	}
	return fmt.Sprintf("https://github.com/apps/%s/installations/new", url.PathEscape(appCfg.AppSlug)), nil
}

func (s *GitHubService) HandleInstallCallback(ctx context.Context, installationID string) error {
	ctx, accessErr := credentialPrincipalContext(ctx, s.credentialOrganizations, s.credentialAuthOff)
	if accessErr != nil {
		return accessErr
	}
	appCfg, err := s.getAppConfig(ctx)
	if err != nil {
		return err
	}
	if !appCfg.isConfigured() {
		return fmt.Errorf("github app is not configured")
	}
	if s.settingsRepo == nil {
		return fmt.Errorf("settings repository not configured")
	}
	installationID = strings.TrimSpace(installationID)
	if installationID == "" {
		return fmt.Errorf("missing installation id")
	}
	if _, err := strconv.ParseInt(installationID, 10, 64); err != nil {
		return fmt.Errorf("invalid installation id")
	}

	values := map[string]string{
		GitHubSettingAuthMode:       GitHubAuthModeApp,
		githubSettingInstallationID: installationID,
		githubSettingConnectedAt:    s.nowFn().UTC().Format(time.RFC3339),
		githubSettingAccountLogin:   "", githubSettingAccountType: "",
	}
	accountLogin, accountType, err := s.fetchInstallationAccountMetadata(ctx, installationID)
	if err == nil {
		values[githubSettingAccountLogin] = accountLogin
		values[githubSettingAccountType] = accountType
	}
	// Persist one coherent connection after network work, rechecking the actor in
	// the settings transaction instead of committing partial connection metadata.
	return s.settingsRepo.SetMany(ctx, values)
}

func (s *GitHubService) Disconnect(ctx context.Context) error {
	if s.personalConnections != nil {
		appCfg, err := s.getAppConfig(ctx)
		if err != nil {
			return err
		}
		mode, err := s.resolveAuthMode(ctx, appCfg)
		if err != nil {
			return err
		}
		if mode == GitHubAuthModePAT {
			c, err := s.PersonalConnection(ctx)
			if err != nil {
				return err
			}
			ok, err := s.DeletePersonalConnection(ctx, c.Revision)
			if err != nil {
				return err
			}
			if !ok && c.Revision != 0 {
				return fmt.Errorf("GitHub settings changed; refresh before disconnecting")
			}
			return nil
		}
	}

	ctx, accessErr := credentialPrincipalContext(ctx, s.credentialOrganizations, s.credentialAuthOff)
	if accessErr != nil {
		return accessErr
	}
	if s.settingsRepo == nil {
		return nil
	}
	appCfg, err := s.getAppConfig(ctx)
	if err != nil {
		return err
	}
	mode, err := s.resolveAuthMode(ctx, appCfg)
	if err != nil {
		return err
	}
	if mode == GitHubAuthModePAT {
		return s.settingsRepo.SetMany(ctx, map[string]string{GitHubSettingPAT: "", GitHubSettingPATUserLogin: ""})
	}
	return s.settingsRepo.SetMany(ctx, map[string]string{githubSettingInstallationID: "", githubSettingAccountLogin: "", githubSettingAccountType: "", githubSettingConnectedAt: ""})
}

// lockProjectClone serializes checkout creation, recovery, replacement and cleanup
// for a project. Waiting requests can be cancelled without touching the checkout.
func (s *GitHubService) lockProjectClone(ctx context.Context, projectID string) (func(), error) {
	value, _ := s.projectCloneLocks.LoadOrStore(projectID, semaphore.NewWeighted(1))
	lock := value.(*semaphore.Weighted)
	if err := lock.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	return func() { lock.Release(1) }, nil
}

func (s *GitHubService) CloneProjectRepo(ctx context.Context, projectID, repoURL string) (string, string, error) {
	ctx, selectErr := s.projectCredential(ctx, projectID)
	if selectErr != nil {
		return "", "", selectErr
	}
	return s.CloneProjectRepoWithEndpoint(ctx, projectID, repoURL, s.GlobalAPIEndpoint(ctx))
}

func (s *GitHubService) CloneProjectRepoWithEndpoint(ctx context.Context, projectID, repoURL, apiEndpoint string) (string, string, error) {
	unlock, err := s.lockProjectClone(ctx, projectID)
	if err != nil {
		return "", "", err
	}
	defer unlock()

	repo, err := ParseGitHubRepoURL(repoURL)
	if err != nil {
		return "", "", err
	}
	if err := ConfigureGitHubRepoEndpoint(&repo, apiEndpoint); err != nil {
		return "", "", err
	}
	root, err := s.ensureRepoRoot(ctx)
	if err != nil {
		return "", "", err
	}

	dest := filepath.Join(root, projectID)
	if _, err := os.Stat(dest); err == nil {
		return "", "", fmt.Errorf("destination already exists: %s", dest)
	} else if !os.IsNotExist(err) {
		return "", "", err
	}

	if err := s.cloneProjectRepo(ctx, repo.CloneURL, localGitCloneURL(repoURL, repo.CloneURL), dest, githubAPIBaseURLForRepo(&repo, s.apiBaseURL)); err != nil {
		return "", "", err
	}
	return dest, repo.HTMLURL, nil
}

// RecoverProjectRepo restores only a missing managed checkout. Unlike URL-change
// recloning, it never replaces an existing file, directory, or symlink.
func (s *GitHubService) RecoverProjectRepo(ctx context.Context, projectID, currentRepoPath, repoURL string) error {
	ctx, selectErr := s.projectCredential(ctx, projectID)
	if selectErr != nil {
		return selectErr
	}
	unlock, err := s.lockProjectClone(ctx, projectID)
	if err != nil {
		return err
	}
	defer unlock()

	repo, err := ParseGitHubRepoURL(repoURL)
	if err != nil {
		return err
	}
	if err := ConfigureGitHubRepoEndpoint(&repo, s.GlobalAPIEndpoint(ctx)); err != nil {
		return err
	}
	root, err := s.ensureRepoRoot(ctx)
	if err != nil {
		return err
	}
	dest := filepath.Join(root, projectID)
	currentAbs, err := filepath.Abs(currentRepoPath)
	if err != nil {
		return err
	}
	destAbs, err := filepath.Abs(dest)
	if err != nil {
		return err
	}
	if currentAbs != destAbs {
		return fmt.Errorf("repository path does not match this project's managed checkout")
	}
	// Mkdir atomically reserves the destination, including against concurrent
	// recovery requests and dangling symlinks that os.Stat treats as missing.
	if err := os.Mkdir(dest, 0755); err != nil {
		return fmt.Errorf("cannot recover repository into an existing or inaccessible path: %w", err)
	}
	if err := s.cloneProjectRepo(ctx, repo.CloneURL, localGitCloneURL(repoURL, repo.CloneURL), dest, githubAPIBaseURLForRepo(&repo, s.apiBaseURL)); err != nil {
		if cleanupErr := os.RemoveAll(dest); cleanupErr != nil {
			return fmt.Errorf("%w; could not remove incomplete checkout: %v", err, cleanupErr)
		}
		return err
	}
	return nil
}

// RecloneProjectRepoAndSave keeps sync out until the replacement and its
// project settings agree. A failed save restores the previous checkout.
func (s *GitHubService) RecloneProjectRepoAndSave(ctx context.Context, projectID, currentRepoPath, repoURL string, save func(string, string) error) error {
	ctx, selectErr := s.projectCredential(ctx, projectID)
	if selectErr != nil {
		return selectErr
	}
	apiEndpoint := s.GlobalAPIEndpoint(ctx)
	unlock, err := s.lockProjectClone(ctx, projectID)
	if err != nil {
		return err
	}
	defer unlock()

	repo, err := ParseGitHubRepoURL(repoURL)
	if err != nil {
		return err
	}
	if err := ConfigureGitHubRepoEndpoint(&repo, apiEndpoint); err != nil {
		return err
	}
	root, err := s.ensureRepoRoot(ctx)
	if err != nil {
		return err
	}

	tmpRoot := filepath.Join(root, ".tmp")
	if err := os.MkdirAll(tmpRoot, 0755); err != nil {
		return err
	}
	tmpDest := filepath.Join(tmpRoot, fmt.Sprintf("%s-%d", projectID, s.nowFn().UnixNano()))
	if err := s.cloneProjectRepo(ctx, repo.CloneURL, localGitCloneURL(repoURL, repo.CloneURL), tmpDest, githubAPIBaseURLForRepo(&repo, s.apiBaseURL)); err != nil {
		_ = os.RemoveAll(tmpDest)
		return err
	}

	dest := filepath.Join(root, projectID)
	backup := ""
	if _, err := os.Stat(dest); err == nil {
		backup = fmt.Sprintf("%s.bak.%d", dest, s.nowFn().UnixNano())
		if err := os.Rename(dest, backup); err != nil {
			_ = os.RemoveAll(tmpDest)
			return err
		}
	}
	if err := os.Rename(tmpDest, dest); err != nil {
		if backup != "" {
			_ = os.Rename(backup, dest)
		}
		_ = os.RemoveAll(tmpDest)
		return err
	}

	if err := save(dest, repo.HTMLURL); err != nil {
		if moveErr := os.Rename(dest, tmpDest); moveErr != nil {
			return errors.Join(err, fmt.Errorf("moving failed replacement: %w", moveErr))
		}
		if backup != "" {
			if restoreErr := os.Rename(backup, dest); restoreErr != nil {
				return errors.Join(err, fmt.Errorf("restoring checkout from %s: %w", backup, restoreErr))
			}
		}
		_ = os.RemoveAll(tmpDest)
		return err
	}
	if backup != "" {
		_ = os.RemoveAll(backup)
	}

	if managed, _ := isPathWithin(root, currentRepoPath); managed {
		currentAbs, _ := filepath.Abs(currentRepoPath)
		destAbs, _ := filepath.Abs(dest)
		if currentAbs != "" && destAbs != "" && currentAbs != destAbs {
			_ = os.RemoveAll(currentAbs)
		}
	}

	return nil
}

func (s *GitHubService) ResolveRepo(ctx context.Context, repoURL, repoPath string) (*GitHubRepoRef, error) {
	repoURL = strings.TrimSpace(repoURL)
	if repoURL != "" {
		repo, err := ParseGitHubRepoURL(repoURL)
		if err != nil {
			return nil, err
		}
		return &repo, nil
	}
	if strings.TrimSpace(repoPath) == "" {
		return nil, fmt.Errorf("project has no repository path")
	}

	repo, remoteName, err := s.resolveRepoFromGitRemotes(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	if repo.FullName == "" {
		return nil, fmt.Errorf("project repository remote %q is not a GitHub repository", remoteName)
	}
	return repo, nil
}

func (s *GitHubService) resolveRepoFromGitRemotes(ctx context.Context, repoPath string) (*GitHubRepoRef, string, error) {
	ordered, err := repositoryRemotes(ctx, repoPath, s.runGit)
	if err != nil {
		return nil, "", err
	}
	return s.resolveNamedRemotes(ctx, repoPath, ordered)
}

func repositoryRemotes(ctx context.Context, repoPath string, run runGitFunc) ([]string, error) {
	remotesOut, err := run(ctx, repoPath, nil, "remote")
	if err != nil {
		return nil, fmt.Errorf("listing git remotes: %w", err)
	}
	seen := map[string]bool{}
	remoteNames := []string{}
	for _, line := range strings.Split(strings.TrimSpace(string(remotesOut)), "\n") {
		name := strings.TrimSpace(line)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		remoteNames = append(remoteNames, name)
	}
	if len(remoteNames) == 0 {
		return nil, fmt.Errorf("project repository has no git remotes")
	}

	preferred := []string{"origin", "upstream"}
	ordered := make([]string, 0, len(remoteNames)+len(preferred))
	for _, name := range preferred {
		if seen[name] {
			ordered = append(ordered, name)
		}
	}
	for _, name := range remoteNames {
		if name != "origin" && name != "upstream" {
			ordered = append(ordered, name)
		}
	}

	return ordered, nil
}
func (s *GitHubService) resolveNamedRemotes(ctx context.Context, repoPath string, ordered []string) (*GitHubRepoRef, string, error) {
	var lastErr error
	for _, name := range ordered {
		out, err := s.runGit(ctx, repoPath, nil, "remote", "get-url", name)
		if err != nil {
			lastErr = fmt.Errorf("reading %s remote: %w", name, err)
			continue
		}
		remoteURL := strings.TrimSpace(string(out))
		if remoteURL == "" {
			lastErr = fmt.Errorf("project repository remote %q has no URL", name)
			continue
		}
		repo, err := ParseGitHubRepoURL(remoteURL)
		if err != nil {
			lastErr = fmt.Errorf("project repository remote %q is not a GitHub repository: %w", name, err)
			continue
		}
		return &repo, name, nil
	}
	if lastErr != nil {
		return nil, "", lastErr
	}
	return nil, "", fmt.Errorf("project repository has no GitHub remotes")
}

func (s *GitHubService) DefaultBranch(ctx context.Context, repo *GitHubRepoRef) (string, error) {
	if repo == nil {
		return "", fmt.Errorf("repository reference is required")
	}
	var response string
	if managed, err := s.managedOperation(&ctx, repo, "read", "DefaultBranch", []any{}, &response); managed {
		return response, err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	s.applyGitHubHeaders(req, token)
	var payload struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := s.doGitHubJSON(req, &payload); err != nil {
		return "", err
	}
	if strings.TrimSpace(payload.DefaultBranch) == "" {
		return "", fmt.Errorf("repository default branch is empty")
	}
	return strings.TrimSpace(payload.DefaultBranch), nil
}

func (s *GitHubService) ReplaceBranchHead(ctx context.Context, repo *GitHubRepoRef, req GitHubReplaceBranchHeadRequest) (string, error) {
	if repo == nil {
		return "", fmt.Errorf("repository reference is required")
	}
	dir := strings.TrimSpace(req.WorktreePath)
	if dir == "" {
		return "", fmt.Errorf("worktree path is required")
	}
	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		return "", fmt.Errorf("branch is required")
	}
	expectedHead := strings.ToLower(strings.TrimSpace(req.ExpectedHead))
	if !isGitHubCommitSHA(expectedHead) {
		return "", fmt.Errorf("expected remote head must be a 40-character GitHub commit SHA")
	}
	if _, err := s.runGit(ctx, dir, nil, "check-ref-format", "refs/heads/"+branch); err != nil {
		return "", fmt.Errorf("invalid replacement branch %q: %w", branch, err)
	}
	currentBranch, err := s.runGit(ctx, dir, nil, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("resolving replacement worktree branch: %w", err)
	}
	if strings.TrimSpace(string(currentBranch)) != branch {
		return "", fmt.Errorf("worktree must be checked out on task branch %q before replacing pull request history", branch)
	}
	status, err := s.runGit(ctx, dir, nil, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return "", fmt.Errorf("checking replacement worktree: %w", err)
	}
	if strings.TrimSpace(string(status)) != "" {
		return "", fmt.Errorf("worktree must be clean before replacing pull request branch history")
	}
	head, err := s.runGit(ctx, dir, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolving replacement worktree HEAD: %w", err)
	}
	headSHA := strings.TrimSpace(string(head))
	if !isGitHubCommitSHA(headSHA) {
		return "", fmt.Errorf("replacement worktree HEAD is not a GitHub commit SHA")
	}

	var response string
	if managed, err := s.managedOperation(&ctx, repo, "replace_branch", "ReplaceBranchHead", req, &response); managed {
		return response, err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return "", err
	}
	remoteURL := strings.TrimSpace(repo.CloneURL)
	if remoteURL == "" && strings.TrimSpace(repo.HTMLURL) != "" {
		remoteURL = strings.TrimRight(repo.HTMLURL, "/") + ".git"
	}
	if remoteURL == "" {
		remoteURL = fmt.Sprintf("%s/%s/%s.git", strings.TrimRight(s.webBaseURL, "/"), url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	}
	lease := fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", branch, expectedHead)
	refspec := fmt.Sprintf("HEAD:refs/heads/%s", branch)
	if _, err := s.runGitWithToken(ctx, dir, token, remoteURL, "push", lease, remoteURL, refspec); err != nil {
		return "", fmt.Errorf("lease-guarded branch replacement failed; remote head may have changed: %w", err)
	}
	return headSHA, nil
}

func isGitHubCommitSHA(value string) bool {
	if len(value) != 40 {
		return false
	}
	for _, c := range value {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// Keep the provider's error intact for retry checks and manual callers. Only
// the operation and branch are suitable for the automatic publication message.
type githubPublishStepError struct {
	operation, branch string
	cause             error
}

func (e *githubPublishStepError) Error() string { return e.cause.Error() }
func (e *githubPublishStepError) Unwrap() error { return e.cause }

func publishStepError(operation, branch string, err error) error {
	if err == nil {
		return nil
	}
	return &githubPublishStepError{operation: operation, branch: branch, cause: err}
}

func (s *GitHubService) PublishBranch(ctx context.Context, repo *GitHubRepoRef, publishReq GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
	if publishReq.PreserveLocalHistory {
		return s.publishTaskHistory(ctx, repo, publishReq)
	}
	return s.publishBranchSnapshot(ctx, repo, publishReq)
}

func (s *GitHubService) publishBranchSnapshot(ctx context.Context, repo *GitHubRepoRef, publishReq GitHubPublishBranchRequest) (*GitHubPublishBranchResult, error) {
	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	branch := strings.TrimSpace(publishReq.Branch)
	if branch == "" {
		return nil, fmt.Errorf("branch is required")
	}
	baseBranch := strings.TrimSpace(publishReq.BaseBranch)
	if baseBranch == "" {
		defaultBranch, err := s.DefaultBranch(ctx, repo)
		if err != nil {
			return nil, publishStepError("resolve the default branch while publishing", branch, fmt.Errorf("resolving default branch: %w", err))
		}
		baseBranch = defaultBranch
	}
	message := strings.TrimSpace(publishReq.CommitMessage)
	if message == "" {
		return nil, fmt.Errorf("commit message is required")
	}

	dir := strings.TrimSpace(publishReq.WorktreePath)
	if dir == "" {
		dir = strings.TrimSpace(publishReq.RepoPath)
	}
	if dir == "" {
		return nil, fmt.Errorf("repository path is required")
	}

	localBase := strings.TrimSpace(publishReq.LocalBaseBranch)
	if localBase == "" {
		localBase = baseBranch
	}
	changes, err := s.collectGitHubBranchChanges(ctx, dir, localBase)
	if err != nil {
		return nil, publishStepError("collect local changes for branch", branch, err)
	}

	var response *GitHubPublishBranchResult
	if managed, err := s.managedOperation(&ctx, repo, "publish_branch", "PublishBranch", publishReq, &response); managed {
		return response, err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return nil, publishStepError("authenticate with GitHub to publish branch", branch, err)
	}
	remoteBaseSHA, err := s.githubBranchCommitSHA(ctx, token, repo, baseBranch)
	if err != nil {
		return nil, publishStepError("look up base branch", baseBranch, fmt.Errorf("resolving remote base branch %q: %w", baseBranch, err))
	}
	parentSHA := remoteBaseSHA
	remoteBranchSHA := ""
	if sha, err := s.githubBranchCommitSHA(ctx, token, repo, branch); err == nil {
		remoteBranchSHA = sha
		parentSHA = sha
	} else if !isGitHubRefMissingError(err) {
		return nil, publishStepError("look up task branch", branch, fmt.Errorf("resolving remote publish branch %q: %w", branch, err))
	}
	if publishReq.AllowMissingBranch && remoteBranchSHA == "" {
		publishReq.RequireNewBranch = true
		publishReq.ExpectedHeadSHA = ""
	}
	if publishReq.RequireNewBranch && remoteBranchSHA != "" {
		return nil, errRemoteBranchExists
	}
	if publishReq.ExpectedHeadSHA != "" && !strings.EqualFold(publishReq.ExpectedHeadSHA, remoteBranchSHA) {
		return nil, errRemotePRChanged
	}
	baseTreeSHA := ""
	if hasGitHubBranchDeletions(changes) {
		baseTreeSHA, err = s.githubCommitTreeSHA(ctx, token, repo, remoteBaseSHA)
		if err != nil {
			return nil, publishStepError("read the remote commit for base branch", baseBranch, err)
		}
		changes, err = s.filterNoOpGitHubTreeDeletions(ctx, token, repo, baseTreeSHA, changes)
		if err != nil {
			return nil, publishStepError("read the Git tree for base branch", baseBranch, err)
		}
	}
	// On first publication only POST a new ref. A concurrent creator must
	// never turn this request into an update, even if it would fast-forward.
	publish := func(sha string) error {
		if !publishReq.RequireNewBranch {
			return s.publishExistingLocalCommitWithToken(ctx, token, repo, branch, sha, false)
		}
		err := s.createGitHubBranchRef(ctx, token, repo, branch, sha)
		if isGitHubRefAlreadyExistsError(err) {
			return errRemoteBranchExists
		}
		return err
	}
	if len(changes) == 0 {
		if remoteBranchSHA == remoteBaseSHA {
			return &GitHubPublishBranchResult{HeadSHA: remoteBranchSHA}, nil
		}
		if remoteBranchSHA == "" {
			if err := publish(remoteBaseSHA); err != nil {
				if publishReq.RequireNewBranch {
					return nil, err
				}
				if !isGitHubRefAlreadyExistsError(err) && !isGitHubNonFastForwardError(err) {
					return nil, err
				}
				concurrentSHA, refErr := s.githubBranchCommitSHA(ctx, token, repo, branch)
				if refErr != nil {
					return nil, publishStepError("confirm creation of branch", branch, fmt.Errorf("confirming concurrently created remote publish branch %q: %w", branch, refErr))
				}
				remoteBranchSHA = concurrentSHA
				parentSHA = concurrentSHA
			} else {
				return &GitHubPublishBranchResult{HeadSHA: remoteBaseSHA}, nil
			}
			if remoteBranchSHA == remoteBaseSHA {
				return &GitHubPublishBranchResult{HeadSHA: remoteBranchSHA}, nil
			}
		}
	}
	if baseTreeSHA == "" {
		baseTreeSHA, err = s.githubCommitTreeSHA(ctx, token, repo, remoteBaseSHA)
		if err != nil {
			return nil, publishStepError("read the remote commit for base branch", baseBranch, err)
		}
	}
	treeSHA := baseTreeSHA
	if len(changes) > 0 {
		treeSHA, err = s.createGitHubTree(ctx, token, repo, baseTreeSHA, changes)
		if err != nil {
			return nil, err
		}
	}
	comparisonStatus := githubComparisonIdentical
	if remoteBranchSHA != "" {
		remoteBranchTreeSHA, treeErr := s.githubCommitTreeSHA(ctx, token, repo, remoteBranchSHA)
		if treeErr != nil {
			return nil, publishStepError("read the remote commit for branch", branch, fmt.Errorf("resolving remote publish branch tree %q: %w", branch, treeErr))
		}
		if remoteBranchSHA != remoteBaseSHA {
			comparisonStatus, err = s.githubCommitComparison(ctx, token, repo, remoteBaseSHA, remoteBranchSHA)
			if err != nil {
				return nil, publishStepError("compare the history of branch", branch, fmt.Errorf("checking remote publish branch ancestry %q: %w", branch, err))
			}
		}
		if remoteBranchTreeSHA == treeSHA {
			if githubBaseIsAncestor(comparisonStatus) {
				return &GitHubPublishBranchResult{HeadSHA: remoteBranchSHA}, nil
			}
		}
	}
	commitParents := githubPublishCommitParents(parentSHA, remoteBaseSHA, comparisonStatus)
	commitSHA, err := s.createGitHubCommit(ctx, token, repo, message, treeSHA, commitParents, publishReq.CommitterName, publishReq.CommitterEmail)
	if err != nil {
		return nil, publishStepError("create the Git commit for branch", branch, err)
	}
	if err := publish(commitSHA); err != nil {
		if publishReq.RequireNewBranch {
			return nil, err
		}
		nonFastForward := isGitHubNonFastForwardError(err)
		if !nonFastForward && !isGitHubRefAlreadyExistsError(err) {
			return nil, err
		}
		latestBranchSHA, refErr := s.githubBranchCommitSHA(ctx, token, repo, branch)
		if refErr != nil {
			return nil, publishStepError("refresh branch", branch, fmt.Errorf("refreshing remote publish branch %q after update rejection: %w", branch, refErr))
		}
		if publishReq.ExpectedHeadSHA != "" && !strings.EqualFold(publishReq.ExpectedHeadSHA, latestBranchSHA) {
			return nil, errRemotePRChanged
		}
		if nonFastForward && latestBranchSHA == parentSHA {
			return nil, err
		}
		latestBranchTreeSHA, treeErr := s.githubCommitTreeSHA(ctx, token, repo, latestBranchSHA)
		if treeErr != nil {
			return nil, publishStepError("read the refreshed commit for branch", branch, fmt.Errorf("resolving refreshed remote publish branch tree %q: %w", branch, treeErr))
		}
		latestComparisonStatus := githubComparisonIdentical
		if latestBranchSHA != remoteBaseSHA {
			latestComparisonStatus, refErr = s.githubCommitComparison(ctx, token, repo, remoteBaseSHA, latestBranchSHA)
			if refErr != nil {
				return nil, publishStepError("compare the refreshed history of branch", branch, fmt.Errorf("checking refreshed remote publish branch ancestry %q: %w", branch, refErr))
			}
		}
		if latestBranchTreeSHA == treeSHA {
			if githubBaseIsAncestor(latestComparisonStatus) {
				return &GitHubPublishBranchResult{HeadSHA: latestBranchSHA}, nil
			}
		}
		retryCommitParents := githubPublishCommitParents(latestBranchSHA, remoteBaseSHA, latestComparisonStatus)
		retryCommitSHA, retryErr := s.createGitHubCommit(ctx, token, repo, message, treeSHA, retryCommitParents, publishReq.CommitterName, publishReq.CommitterEmail)
		if retryErr != nil {
			return nil, publishStepError("create the Git commit for branch", branch, retryErr)
		}
		if err := s.publishExistingLocalCommitWithToken(ctx, token, repo, branch, retryCommitSHA, false); err != nil {
			return nil, err
		}
		return s.createdGitHubPublishBranchResult(ctx, token, repo, retryCommitSHA, retryCommitParents[0]), nil
	}
	return s.createdGitHubPublishBranchResult(ctx, token, repo, commitSHA, commitParents[0]), nil
}

func (s *GitHubService) createdGitHubPublishBranchResult(ctx context.Context, token string, repo *GitHubRepoRef, commitSHA, parentSHA string) *GitHubPublishBranchResult {
	result := &GitHubPublishBranchResult{HeadSHA: commitSHA, CreatedCommit: true, ParentSHA: strings.TrimSpace(parentSHA)}
	if !isGitHubCommitSHA(commitSHA) {
		return result
	}
	stats, err := s.githubCommitStats(ctx, token, repo, commitSHA)
	if err != nil {
		applog.Infof("[github] error reading published commit stats sha=%s: %v", commitSHA, err)
	} else {
		result.CommitStats = stats
	}
	return result
}

func (s *GitHubService) githubCommitStats(ctx context.Context, token string, repo *GitHubRepoRef, commitSHA string) (*GitHubPublishedCommitStats, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), url.PathEscape(commitSHA))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	s.applyGitHubHeaders(req, token)
	var payload struct {
		Stats struct {
			Additions int `json:"additions"`
			Deletions int `json:"deletions"`
		} `json:"stats"`
		Files []struct {
			Filename string `json:"filename"`
		} `json:"files"`
	}
	if err := s.doGitHubJSON(req, &payload); err != nil {
		return nil, err
	}
	changedFiles := make([]string, 0, len(payload.Files))
	seen := map[string]bool{}
	for _, file := range payload.Files {
		path := file.Filename
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		changedFiles = append(changedFiles, path)
	}
	return &GitHubPublishedCommitStats{
		Insertions:   payload.Stats.Additions,
		Deletions:    payload.Stats.Deletions,
		FilesChanged: len(changedFiles),
		ChangedFiles: changedFiles,
	}, nil
}

func (s *GitHubService) publishExistingLocalCommitWithToken(ctx context.Context, token string, repo *GitHubRepoRef, branch, sha string, force bool) error {
	branch = strings.TrimSpace(branch)
	sha = strings.TrimSpace(sha)
	if branch == "" || sha == "" {
		return fmt.Errorf("branch and sha are required")
	}
	payload := map[string]any{"sha": sha, "force": force}
	body, _ := json.Marshal(payload)
	updateEndpoint := fmt.Sprintf("%s/repos/%s/%s/git/refs/heads/%s", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), pathEscapeGitRef(branch))
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, updateEndpoint, bytes.NewReader(body))
	if err != nil {
		return publishStepError("update branch", branch, err)
	}
	s.applyGitHubHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")
	if err := s.doGitHubJSON(req, nil); err == nil {
		return nil
	} else if !isGitHubRefMissingError(err) {
		return publishStepError("update branch", branch, err)
	}

	return s.createGitHubBranchRef(ctx, token, repo, branch, sha)
}

func (s *GitHubService) createGitHubBranchRef(ctx context.Context, token string, repo *GitHubRepoRef, branch, sha string) error {
	createPayload := map[string]any{"ref": "refs/heads/" + branch, "sha": sha}
	createBody, _ := json.Marshal(createPayload)
	createEndpoint := fmt.Sprintf("%s/repos/%s/%s/git/refs", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	createReq, err := http.NewRequestWithContext(ctx, http.MethodPost, createEndpoint, bytes.NewReader(createBody))
	if err != nil {
		return publishStepError("create branch", branch, err)
	}
	s.applyGitHubHeaders(createReq, token)
	createReq.Header.Set("Content-Type", "application/json")
	return publishStepError("create branch", branch, s.doGitHubJSON(createReq, nil))
}

func (s *GitHubService) githubBranchCommitSHA(ctx context.Context, token string, repo *GitHubRepoRef, branch string) (string, error) {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return "", fmt.Errorf("branch is required")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/ref/heads/%s", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), pathEscapeGitRef(branch))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	s.applyGitHubHeaders(req, token)
	var payload struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := s.doGitHubJSON(req, &payload); err != nil {
		return "", err
	}
	if strings.TrimSpace(payload.Object.SHA) == "" {
		return "", fmt.Errorf("branch commit sha is empty")
	}
	return strings.TrimSpace(payload.Object.SHA), nil
}

func (s *GitHubService) githubCommitTreeSHA(ctx context.Context, token string, repo *GitHubRepoRef, commitSHA string) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/commits/%s", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), url.PathEscape(commitSHA))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	s.applyGitHubHeaders(req, token)
	var payload struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := s.doGitHubJSON(req, &payload); err != nil {
		return "", err
	}
	if strings.TrimSpace(payload.Tree.SHA) == "" {
		return "", fmt.Errorf("base commit tree sha is empty")
	}
	return strings.TrimSpace(payload.Tree.SHA), nil
}

const (
	githubComparisonAhead     = "ahead"
	githubComparisonBehind    = "behind"
	githubComparisonDiverged  = "diverged"
	githubComparisonIdentical = "identical"
)

func (s *GitHubService) githubCommitComparison(ctx context.Context, token string, repo *GitHubRepoRef, baseSHA, headSHA string) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), url.PathEscape(baseSHA), url.PathEscape(headSHA))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	s.applyGitHubHeaders(req, token)
	var payload struct {
		Status string `json:"status"`
	}
	if err := s.doGitHubJSON(req, &payload); err != nil {
		return "", err
	}
	status := strings.ToLower(strings.TrimSpace(payload.Status))
	switch status {
	case githubComparisonAhead, githubComparisonBehind, githubComparisonDiverged, githubComparisonIdentical:
		return status, nil
	default:
		return "", fmt.Errorf("GitHub comparison returned unknown status %q", payload.Status)
	}
}

func githubBaseIsAncestor(comparisonStatus string) bool {
	return comparisonStatus == githubComparisonAhead || comparisonStatus == githubComparisonIdentical
}

// githubTreeBlobUploadConcurrency bounds how many independent blob uploads run
// in parallel during branch publication. It is intentionally conservative to
// avoid overwhelming the GitHub API while still overlapping independent uploads.
const githubTreeBlobUploadConcurrency = 4

func hasGitHubBranchDeletions(changes []githubBranchChange) bool {
	for _, change := range changes {
		if change.Delete {
			return true
		}
	}
	return false
}

type githubTreeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

func (s *GitHubService) filterNoOpGitHubTreeDeletions(ctx context.Context, token string, repo *GitHubRepoRef, baseTreeSHA string, changes []githubBranchChange) ([]githubBranchChange, error) {
	if !hasGitHubBranchDeletions(changes) {
		return changes, nil
	}

	entries, truncated, err := s.githubTreeEntries(ctx, token, repo, baseTreeSHA, true)
	if err != nil {
		return nil, fmt.Errorf("reading remote base tree: %w", err)
	}
	remotePaths := make(map[string]githubTreeEntry, len(entries))
	for _, entry := range entries {
		remotePaths[entry.Path] = entry
	}

	treeCache := make(map[string]map[string]githubTreeEntry)
	filtered := make([]githubBranchChange, 0, len(changes))
	for _, change := range changes {
		if !change.Delete {
			filtered = append(filtered, change)
			continue
		}
		if entry, exists := remotePaths[change.Path]; exists {
			updated, compatible := compatibleGitHubTreeDeletion(change, entry)
			if !compatible {
				return nil, incompatibleGitHubTreeDeletionError(change, entry)
			}
			filtered = append(filtered, updated)
			continue
		}
		if !truncated {
			continue
		}
		entry, exists, err := s.githubTreePathEntry(ctx, token, repo, baseTreeSHA, change.Path, treeCache)
		if err != nil {
			return nil, fmt.Errorf("checking remote base tree path %q: %w", change.Path, err)
		}
		if exists {
			updated, compatible := compatibleGitHubTreeDeletion(change, entry)
			if !compatible {
				return nil, incompatibleGitHubTreeDeletionError(change, entry)
			}
			filtered = append(filtered, updated)
		}
	}
	return filtered, nil
}

func (s *GitHubService) githubTreeEntries(ctx context.Context, token string, repo *GitHubRepoRef, treeSHA string, recursive bool) ([]githubTreeEntry, bool, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/trees/%s", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), url.PathEscape(treeSHA))
	if recursive {
		endpoint += "?recursive=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, err
	}
	s.applyGitHubHeaders(req, token)
	var payload struct {
		Tree      []githubTreeEntry `json:"tree"`
		Truncated bool              `json:"truncated"`
	}
	if err := s.doGitHubJSON(req, &payload); err != nil {
		return nil, false, err
	}
	return payload.Tree, payload.Truncated, nil
}

func compatibleGitHubTreeDeletion(change githubBranchChange, entry githubTreeEntry) (githubBranchChange, bool) {
	localType := githubTreeTypeForMode(change.Mode)
	if entry.Type != localType {
		return change, false
	}
	if localType == "blob" && (change.Mode == "120000") != (entry.Mode == "120000") {
		return change, false
	}
	if strings.TrimSpace(entry.Mode) != "" {
		change.Mode = entry.Mode
	}
	return change, true
}

func incompatibleGitHubTreeDeletionError(change githubBranchChange, entry githubTreeEntry) error {
	return fmt.Errorf("remote base tree path %q has type %q mode %q, incompatible with task deletion type %q mode %q", change.Path, entry.Type, entry.Mode, githubTreeTypeForMode(change.Mode), change.Mode)
}

func githubTreeTypeForMode(mode string) string {
	if mode == "160000" {
		return "commit"
	}
	if mode == "040000" {
		return "tree"
	}
	return "blob"
}

func (s *GitHubService) githubTreePathEntry(ctx context.Context, token string, repo *GitHubRepoRef, baseTreeSHA, treePath string, cache map[string]map[string]githubTreeEntry) (githubTreeEntry, bool, error) {
	currentTreeSHA := baseTreeSHA
	parts := strings.Split(treePath, "/")
	for i, part := range parts {
		entries, ok := cache[currentTreeSHA]
		if !ok {
			fetched, truncated, err := s.githubTreeEntries(ctx, token, repo, currentTreeSHA, false)
			if err != nil {
				return githubTreeEntry{}, false, err
			}
			if truncated {
				return githubTreeEntry{}, false, fmt.Errorf("non-recursive tree response for %q was truncated", currentTreeSHA)
			}
			entries = make(map[string]githubTreeEntry, len(fetched))
			for _, entry := range fetched {
				entries[entry.Path] = entry
			}
			cache[currentTreeSHA] = entries
		}
		entry, exists := entries[part]
		if !exists {
			return githubTreeEntry{}, false, nil
		}
		if i == len(parts)-1 {
			return entry, true, nil
		}
		if entry.Type != "tree" || strings.TrimSpace(entry.SHA) == "" {
			return githubTreeEntry{}, false, nil
		}
		currentTreeSHA = entry.SHA
	}
	return githubTreeEntry{}, false, nil
}

// Keep inline text small enough to avoid turning a batch of files into an
// unbounded tree request. These are local budgets, not GitHub API limits.
const (
	githubTreeInlineFileBytes = 64 << 10
	githubTreeInlineBudget    = 2 << 20
)

// GitHub accepts either content or sha for a blob. JSON strings cannot
// round-trip arbitrary bytes, so binary and special files keep using blobs.
func inlineTreeContent(change githubBranchChange, remaining int) (string, int) {
	if (change.Mode != "100644" && change.Mode != "100755") ||
		len(change.Content) > githubTreeInlineFileBytes || len(change.Content) > remaining ||
		!utf8.Valid(change.Content) || bytes.IndexByte(change.Content, 0) >= 0 {
		return "", 0
	}
	text := string(change.Content)
	encoded, _ := json.Marshal(text)
	if len(encoded) > remaining {
		return "", 0
	}
	return text, len(encoded)
}

func (s *GitHubService) createGitHubTree(ctx context.Context, token string, repo *GitHubRepoRef, baseTreeSHA string, changes []githubBranchChange) (string, error) {
	// Preserve deterministic original ordering of the tree entries. Each blob
	// SHA is written back into the entry at its original index, so parallel
	// uploads never reorder the tree or misattribute a SHA to the wrong path.
	tree := make([]map[string]any, len(changes))
	blobIndexes := make([]int, 0, len(changes))
	remaining := githubTreeInlineBudget
	for i, change := range changes {
		entryType := "blob"
		if change.Delete {
			entryType = githubTreeTypeForMode(change.Mode)
		}
		entry := map[string]any{"path": change.Path, "mode": change.Mode, "type": entryType}
		if change.Delete {
			entry["sha"] = nil
		} else if text, cost := inlineTreeContent(change, remaining); cost > 0 {
			entry["content"] = text
			remaining -= cost
		} else {
			blobIndexes = append(blobIndexes, i)
		}
		tree[i] = entry
	}

	upload := func(indexes []int) error {
		// Deletion-only changes never start blob workers.
		if len(indexes) > 0 {
			group, groupCtx := errgroup.WithContext(ctx)
			group.SetLimit(githubTreeBlobUploadConcurrency)
			for _, idx := range indexes {
				idx := idx
				change := changes[idx]
				group.Go(func() error {
					blobSHA, err := s.createGitHubBlob(groupCtx, token, repo, change.Content)
					if err != nil {
						return fmt.Errorf("creating blob for %s: %w", change.Path, err)
					}
					tree[idx]["sha"] = blobSHA
					return nil
				})
			}
			if err := group.Wait(); err != nil {
				return publishStepError("upload file contents for branch", "", err)
			}
		}

		return nil
	}
	if err := upload(blobIndexes); err != nil {
		return "", err
	}
	sha, err := s.postGitHubTree(ctx, token, repo, baseTreeSHA, tree)
	// A proxy or enterprise instance may enforce a smaller request limit.
	// Only retry an explicit 413, never a dropped connection or ambiguous write.
	var response *httpretry.ResponseError
	if remaining == githubTreeInlineBudget || !errors.As(err, &response) || response.StatusCode != http.StatusRequestEntityTooLarge {
		return sha, err
	}
	blobIndexes = blobIndexes[:0]
	for i, entry := range tree {
		if _, ok := entry["content"]; ok {
			delete(entry, "content")
			blobIndexes = append(blobIndexes, i)
		}
	}
	if err := upload(blobIndexes); err != nil {
		return "", err
	}
	return s.postGitHubTree(ctx, token, repo, baseTreeSHA, tree)
}

func (s *GitHubService) postGitHubTree(ctx context.Context, token string, repo *GitHubRepoRef, baseTreeSHA string, tree []map[string]any) (string, error) {
	payload := map[string]any{"base_tree": baseTreeSHA, "tree": tree}
	body, _ := json.Marshal(payload)
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/trees", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", publishStepError("create the Git tree for branch", "", err)
	}
	s.applyGitHubHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")
	var created struct {
		SHA string `json:"sha"`
	}
	if err := s.doGitHubJSON(req, &created); err != nil {
		return "", publishStepError("create the Git tree for branch", "", err)
	}
	if strings.TrimSpace(created.SHA) == "" {
		return "", publishStepError("create the Git tree for branch", "", fmt.Errorf("created tree sha is empty"))
	}
	return strings.TrimSpace(created.SHA), nil
}

func (s *GitHubService) createGitHubBlob(ctx context.Context, token string, repo *GitHubRepoRef, content []byte) (string, error) {
	payload := map[string]any{"content": base64.StdEncoding.EncodeToString(content), "encoding": "base64"}
	body, _ := json.Marshal(payload)
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/blobs", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	s.applyGitHubHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")
	var created struct {
		SHA string `json:"sha"`
	}
	if err := s.doGitHubJSON(req, &created); err != nil {
		return "", err
	}
	if strings.TrimSpace(created.SHA) == "" {
		return "", fmt.Errorf("created blob sha is empty")
	}
	return strings.TrimSpace(created.SHA), nil
}

func githubPublishCommitParents(primaryParentSHA, baseSHA, comparisonStatus string) []string {
	primaryParentSHA = strings.TrimSpace(primaryParentSHA)
	baseSHA = strings.TrimSpace(baseSHA)
	if comparisonStatus == githubComparisonBehind && baseSHA != "" {
		return []string{baseSHA}
	}
	parents := make([]string, 0, 2)
	if primaryParentSHA != "" {
		parents = append(parents, primaryParentSHA)
	}
	if baseSHA != "" && baseSHA != primaryParentSHA && comparisonStatus == githubComparisonDiverged {
		parents = append(parents, baseSHA)
	}
	return parents
}

func (s *GitHubService) createGitHubCommit(ctx context.Context, token string, repo *GitHubRepoRef, message, treeSHA string, parentSHAs []string, committerName, committerEmail string) (string, error) {
	gitCtx := s.GitContext(ctx)
	if gitidentity.Configured(gitCtx) {
		if err := gitidentity.RequireCommit(gitCtx); err != nil {
			return "", err
		}
		identity, err := gitidentity.Resolve(gitCtx)
		if err != nil {
			return "", err
		}
		if identity.Name != "" {
			committerName = identity.Name
		}
		if identity.Email != "" {
			committerEmail = identity.Email
		}
	}
	payload := map[string]any{"message": message, "tree": treeSHA, "parents": parentSHAs}
	if gitidentity.Configured(gitCtx) && strings.TrimSpace(committerName) != "" && strings.TrimSpace(committerEmail) != "" {
		payload["author"] = map[string]string{"name": committerName, "email": committerEmail}
	}
	if strings.TrimSpace(committerName) != "" && strings.TrimSpace(committerEmail) != "" {
		payload["committer"] = map[string]string{"name": strings.TrimSpace(committerName), "email": strings.TrimSpace(committerEmail)}
	}
	body, _ := json.Marshal(payload)
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/commits", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	s.applyGitHubHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")
	var created struct {
		SHA string `json:"sha"`
	}
	if err := s.doGitHubJSON(req, &created); err != nil {
		return "", err
	}
	if strings.TrimSpace(created.SHA) == "" {
		return "", fmt.Errorf("created commit sha is empty")
	}
	return strings.TrimSpace(created.SHA), nil
}

func isGitHubNotFoundError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "github api request failed (404)")
}

func isGitHubAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "github api request failed (422)") && strings.Contains(msg, "already_exists")
}

func isGitHubRefMissingError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "github api request failed (404)") || strings.Contains(msg, "reference does not exist")
}

func isGitHubRefAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "github api request failed (422)") && strings.Contains(msg, "reference already exists")
}

func isGitHubNonFastForwardError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "github api request failed (422)") && strings.Contains(msg, "not a fast forward")
}

func pathEscapeGitRef(ref string) string {
	parts := strings.Split(ref, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

const gitHubModeLookupChunkArgBytes = 64 * 1024

func collectGitHubBranchChanges(ctx context.Context, dir, baseBranch string) ([]githubBranchChange, error) {
	return collectGitHubBranchChangesWithGit(ctx, dir, baseBranch, defaultRunGit)
}

func (s *GitHubService) collectGitHubBranchChanges(ctx context.Context, dir, baseBranch string) ([]githubBranchChange, error) {
	return collectGitHubBranchChangesWithGit(ctx, dir, baseBranch, s.runGit)
}

func collectGitHubBranchChangesWithGit(ctx context.Context, dir, baseBranch string, runGit runGitFunc) ([]githubBranchChange, error) {
	tracked, err := collectTrackedGitHubBranchChanges(ctx, dir, baseBranch, runGit)
	if err != nil {
		return nil, err
	}
	untracked, err := collectUntrackedGitHubBranchChanges(ctx, dir, runGit)
	if err != nil {
		return nil, err
	}
	changesByPath := make(map[string]githubBranchChange, len(tracked)+len(untracked))
	for _, change := range tracked {
		changesByPath[change.Path] = change
	}
	for _, change := range untracked {
		changesByPath[change.Path] = change
	}
	paths := make([]string, 0, len(changesByPath))
	for path := range changesByPath {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	changes := make([]githubBranchChange, 0, len(paths))
	for _, path := range paths {
		changes = append(changes, changesByPath[path])
	}
	return changes, nil
}

func collectTrackedGitHubBranchChanges(ctx context.Context, dir, baseBranch string, runGit runGitFunc) ([]githubBranchChange, error) {
	// Compare from the immutable point where the task and local base diverged.
	// Comparing their current trees directly makes changes added only to a moving
	// local base look like task-authored deletions. Those false deletions can then
	// be rejected when the patch is applied to an older remote base tree.
	mergeBaseOut, err := runGit(ctx, dir, nil, "merge-base", "refs/heads/"+baseBranch, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("resolving task merge base with %q: %w: %s", baseBranch, err, strings.TrimSpace(string(mergeBaseOut)))
	}
	mergeBase := strings.TrimSpace(string(mergeBaseOut))
	if mergeBase == "" {
		return nil, fmt.Errorf("resolving task merge base with %q returned an empty revision", baseBranch)
	}
	out, err := runGit(ctx, dir, nil, "diff", "--name-status", "-z", mergeBase)
	if err != nil {
		return nil, fmt.Errorf("checking changed files: %w: %s", err, strings.TrimSpace(string(out)))
	}
	fields := strings.Split(string(out), "\x00")
	type trackedChange struct {
		path   string
		delete bool
	}
	parsed := make([]trackedChange, 0)
	modePaths := make([]string, 0)
	seenModePath := make(map[string]struct{})
	for i := 0; i < len(fields); {
		status := strings.TrimSpace(fields[i])
		i++
		if status == "" {
			continue
		}
		code := status[:1]
		var path string
		if code == "R" || code == "C" {
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("malformed git diff name-status output")
			}
			oldPath := cleanGitHubTreePath(fields[i])
			i++
			path = cleanGitHubTreePath(fields[i])
			i++
			if code == "R" && oldPath != "" && oldPath != path {
				parsed = append(parsed, trackedChange{path: oldPath, delete: true})
			}
		} else {
			if i >= len(fields) {
				return nil, fmt.Errorf("malformed git diff name-status output")
			}
			path = cleanGitHubTreePath(fields[i])
			i++
		}
		if path == "" {
			continue
		}
		delete := code == "D"
		parsed = append(parsed, trackedChange{path: path, delete: delete})
		if !delete {
			if _, ok := seenModePath[path]; !ok {
				seenModePath[path] = struct{}{}
				modePaths = append(modePaths, path)
			}
		}
	}
	modes, err := gitHubTreeModes(ctx, dir, modePaths, runGit)
	if err != nil {
		return nil, err
	}
	deletionPaths := make([]string, 0)
	for _, parsedChange := range parsed {
		if parsedChange.delete {
			deletionPaths = append(deletionPaths, parsedChange.path)
		}
	}
	deletionModes, err := gitHubTreeModesAtRef(ctx, dir, mergeBase, deletionPaths, runGit)
	if err != nil {
		return nil, err
	}
	changes := make([]githubBranchChange, 0, len(parsed))
	for _, parsedChange := range parsed {
		if parsedChange.delete {
			mode := deletionModes[parsedChange.path]
			if mode == "" {
				mode = "100644"
			}
			changes = append(changes, githubBranchChange{Path: parsedChange.path, Mode: mode, Delete: true})
			continue
		}
		mode := trackedGitHubTreeMode(dir, parsedChange.path, modes[parsedChange.path])
		content, err := readGitHubTreeFileContent(ctx, dir, parsedChange.path, mode)
		if err != nil {
			return nil, err
		}
		changes = append(changes, githubBranchChange{Path: parsedChange.path, Content: content, Mode: mode})
	}
	return changes, nil
}

func collectUntrackedGitHubBranchChanges(ctx context.Context, dir string, runGit runGitFunc) ([]githubBranchChange, error) {
	out, err := runGit(ctx, dir, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, fmt.Errorf("checking untracked files: %w: %s", err, strings.TrimSpace(string(out)))
	}
	fields := strings.Split(string(out), "\x00")
	changes := make([]githubBranchChange, 0, len(fields))
	for _, field := range fields {
		path := cleanGitHubTreePath(field)
		if path == "" {
			continue
		}
		absPath := filepath.Join(dir, filepath.FromSlash(path))
		info, err := os.Lstat(absPath)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		mode := gitHubTreeModeFromFileInfo(info)
		content, err := readGitHubTreeFileContent(ctx, dir, path, mode)
		if err != nil {
			return nil, err
		}
		changes = append(changes, githubBranchChange{Path: path, Content: content, Mode: mode})
	}
	return changes, nil
}

func readGitHubTreeFileContent(ctx context.Context, dir, relPath, mode string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absPath := filepath.Join(dir, filepath.FromSlash(relPath))
	if mode == "120000" {
		target, err := os.Readlink(absPath)
		if err != nil {
			return nil, fmt.Errorf("reading symlink %s: %w", relPath, err)
		}
		return []byte(target), nil
	}
	content, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("reading changed file %s: %w", relPath, err)
	}
	return content, nil
}

func cleanGitHubTreePath(path string) string {
	path = strings.TrimSpace(filepath.ToSlash(path))
	path = strings.TrimPrefix(path, "./")
	if path == "." || path == "" || strings.HasPrefix(path, "../") || strings.Contains(path, "/../") || strings.HasPrefix(path, "/") {
		return ""
	}
	return path
}

func gitHubTreeModes(ctx context.Context, dir string, relPaths []string, runGit runGitFunc) (map[string]string, error) {
	modes := make(map[string]string, len(relPaths))
	for _, chunk := range chunkGitHubModeLookupPaths(relPaths) {
		args := make([]string, 0, len(chunk)+4)
		args = append(args, "ls-files", "-s", "-z", "--")
		args = append(args, chunk...)
		out, err := runGit(ctx, dir, nil, args...)
		if err != nil {
			return nil, fmt.Errorf("checking indexed file modes: %w: %s", err, strings.TrimSpace(string(out)))
		}
		for _, record := range strings.Split(string(out), "\x00") {
			if record == "" {
				continue
			}
			tab := strings.IndexByte(record, '\t')
			if tab < 0 {
				continue
			}
			meta := record[:tab]
			path := cleanGitHubTreePath(record[tab+1:])
			if path == "" {
				continue
			}
			modeEnd := strings.IndexByte(meta, ' ')
			if modeEnd < 0 {
				continue
			}
			switch mode := meta[:modeEnd]; mode {
			case "100755", "120000":
				modes[path] = mode
			case "100644":
				modes[path] = mode
			}
		}
	}
	return modes, nil
}

func gitHubTreeModesAtRef(ctx context.Context, dir, ref string, relPaths []string, runGit runGitFunc) (map[string]string, error) {
	modes := make(map[string]string, len(relPaths))
	for _, chunk := range chunkGitHubModeLookupPaths(relPaths) {
		args := make([]string, 0, len(chunk)+4)
		args = append(args, "ls-tree", "-z", ref, "--")
		args = append(args, chunk...)
		out, err := runGit(ctx, dir, nil, args...)
		if err != nil {
			return nil, fmt.Errorf("checking base tree modes: %w: %s", err, strings.TrimSpace(string(out)))
		}
		for _, record := range strings.Split(string(out), "\x00") {
			if record == "" {
				continue
			}
			tab := strings.IndexByte(record, '\t')
			if tab < 0 {
				continue
			}
			meta := strings.Fields(record[:tab])
			path := cleanGitHubTreePath(record[tab+1:])
			if len(meta) < 2 || path == "" {
				continue
			}
			switch mode := meta[0]; mode {
			case "100644", "100755", "120000", "160000":
				modes[path] = mode
			}
		}
	}
	return modes, nil
}

func chunkGitHubModeLookupPaths(paths []string) [][]string {
	if len(paths) == 0 {
		return nil
	}
	chunks := make([][]string, 0, (len(paths)/256)+1)
	start := 0
	bytesInChunk := 0
	for i, path := range paths {
		pathBytes := len(path) + 1
		if i > start && bytesInChunk+pathBytes > gitHubModeLookupChunkArgBytes {
			chunks = append(chunks, paths[start:i])
			start = i
			bytesInChunk = 0
		}
		bytesInChunk += pathBytes
	}
	chunks = append(chunks, paths[start:])
	return chunks
}

func trackedGitHubTreeMode(dir, relPath, indexedMode string) string {
	switch indexedMode {
	case "100755", "120000":
		return indexedMode
	}
	return gitHubTreeModeFromLstat(dir, relPath)
}

func gitHubTreeModeFromLstat(dir, relPath string) string {
	absPath := filepath.Join(dir, filepath.FromSlash(relPath))
	if info, err := os.Lstat(absPath); err == nil {
		return gitHubTreeModeFromFileInfo(info)
	}
	return "100644"
}

func gitHubTreeModeFromFileInfo(info os.FileInfo) string {
	if info != nil && info.Mode()&0111 != 0 {
		return "100755"
	}
	return "100644"
}

func (s *GitHubService) GetPullRequest(ctx context.Context, repo *GitHubRepoRef, number int) (*GitHubPullRequest, error) {
	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	if number <= 0 {
		return nil, fmt.Errorf("pull request number must be positive")
	}

	var response *GitHubPullRequest
	if managed, err := s.managedOperation(&ctx, repo, "read", "GetPullRequest", []any{number}, &response); managed {
		return response, err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	s.applyGitHubHeaders(req, token)

	var pr struct {
		Number int    `json:"number"`
		URL    string `json:"html_url"`
		Body   string `json:"body"`
		State  string `json:"state"`
		Merged bool   `json:"merged"`
		Base   struct {
			Ref string `json:"ref"`
		} `json:"base"`
		Head struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	}
	if err := s.doGitHubJSON(req, &pr); err != nil {
		return nil, err
	}
	return &GitHubPullRequest{Number: pr.Number, URL: pr.URL, Body: pr.Body, State: pr.State, Merged: pr.Merged, HeadRef: pr.Head.Ref, HeadRepoFullName: pr.Head.Repo.FullName, HeadSHA: pr.Head.SHA, BaseRef: pr.Base.Ref}, nil
}

func (s *GitHubService) UpdatePullRequestBody(ctx context.Context, repo *GitHubRepoRef, number int, body string) error {
	if repo == nil {
		return fmt.Errorf("repository reference is required")
	}
	if number <= 0 {
		return fmt.Errorf("pull request number must be positive")
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return fmt.Errorf("pull request body is required")
	}

	if managed, err := s.managedOperation(&ctx, repo, "publish_pr", "UpdatePullRequestBody", []any{number, body}, nil); managed {
		return err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	req, err := s.newGitHubJSONRequest(ctx, http.MethodPatch, endpoint, token, map[string]string{"body": body})
	if err != nil {
		return err
	}
	return s.doGitHubJSON(req, nil)
}

func (s *GitHubService) FindPullRequestByBranch(ctx context.Context, repo *GitHubRepoRef, branch string) (*GitHubPullRequest, error) {
	var response *GitHubPullRequest
	if managed, err := s.managedOperation(&ctx, repo, "read", "FindPullRequestByBranch", []any{branch}, &response); managed {
		return response, err
	}

	return s.findPullRequest(ctx, repo, branch, "", "")
}

func (s *GitHubService) FindPullRequestForTarget(ctx context.Context, repo *GitHubRepoRef, head, headRepo, base string) (*GitHubPullRequest, error) {
	var response *GitHubPullRequest
	if managed, err := s.managedOperation(&ctx, repo, "read", "FindPullRequestForTarget", []any{head, headRepo, base}, &response); managed {
		return response, err
	}

	return s.findPullRequest(ctx, repo, head, headRepo, base)
}
func (s *GitHubService) findPullRequest(ctx context.Context, repo *GitHubRepoRef, branch, headRepo, base string) (*GitHubPullRequest, error) {
	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return nil, fmt.Errorf("branch is required")
	}

	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return nil, err
	}

	headName := branch
	if !strings.Contains(headName, ":") {
		headName = repo.Owner + ":" + headName
	}
	head := url.QueryEscape(headName)
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls?state=all&head=%s", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), head)
	if base != "" {
		endpoint += "&base=" + url.QueryEscape(base) + "&per_page=100"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	s.applyGitHubHeaders(req, token)

	var prs []struct {
		Number int    `json:"number"`
		URL    string `json:"html_url"`
		Body   string `json:"body"`
		State  string `json:"state"`
		Base   struct {
			Ref string `json:"ref"`
		} `json:"base"`
		Head struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	}
	if err := s.doGitHubJSON(req, &prs); err != nil {
		return nil, err
	}
	if len(prs) == 0 {
		return nil, nil
	}
	if headRepo != "" {
		for _, pr := range prs {
			if IsOpenPullRequestState(pr.State) && strings.EqualFold(pr.Head.Repo.FullName, headRepo) && pr.Base.Ref == base {
				return &GitHubPullRequest{Number: pr.Number, URL: pr.URL, Body: pr.Body, State: pr.State, HeadRef: pr.Head.Ref, HeadRepoFullName: pr.Head.Repo.FullName, HeadSHA: pr.Head.SHA, BaseRef: pr.Base.Ref}, nil
			}
		}
		return nil, nil
	}
	selected := prs[0]
	for _, pr := range prs {
		if IsOpenPullRequestState(pr.State) {
			selected = pr
			break
		}
	}
	return &GitHubPullRequest{Number: selected.Number, URL: selected.URL, Body: selected.Body, State: selected.State, HeadRef: selected.Head.Ref, HeadRepoFullName: selected.Head.Repo.FullName, HeadSHA: selected.Head.SHA, BaseRef: selected.Base.Ref}, nil
}

func (s *GitHubService) CreatePullRequest(ctx context.Context, repo *GitHubRepoRef, createReq GitHubCreatePullRequestRequest) (*GitHubPullRequest, error) {
	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	if strings.TrimSpace(createReq.Title) == "" || strings.TrimSpace(createReq.Head) == "" || strings.TrimSpace(createReq.Base) == "" {
		return nil, fmt.Errorf("pull request title/head/base are required")
	}

	var response *GitHubPullRequest
	if managed, err := s.managedOperation(&ctx, repo, "publish_pr", "CreatePullRequest", createReq, &response); managed {
		return response, err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return nil, err
	}

	payload := map[string]any{
		"title": createReq.Title,
		"head":  createReq.Head,
		"base":  createReq.Base,
		"body":  createReq.Body,
		"draft": createReq.Draft,
	}
	if createReq.HeadRepo != "" {
		payload["head_repo"] = createReq.HeadRepo
	}
	body, _ := json.Marshal(payload)

	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	s.applyGitHubHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	var created struct {
		Number int    `json:"number"`
		URL    string `json:"html_url"`
		Body   string `json:"body"`
		State  string `json:"state"`
		Base   struct {
			Ref string `json:"ref"`
		} `json:"base"`
		Head struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	}
	if err := s.doGitHubJSON(req, &created); err != nil {
		return nil, err
	}

	return &GitHubPullRequest{Number: created.Number, URL: created.URL, Body: created.Body, State: created.State, HeadRef: created.Head.Ref, HeadRepoFullName: created.Head.Repo.FullName, HeadSHA: created.Head.SHA, BaseRef: created.Base.Ref}, nil
}

func (s *GitHubService) EnsureIssueLabels(ctx context.Context, repo *GitHubRepoRef, requested []string) error {
	if repo == nil {
		return fmt.Errorf("repository reference is required")
	}
	labels, err := cleanGitHubIssueLabels(requested)
	if err != nil {
		return err
	}
	if len(labels) == 0 {
		return nil
	}
	if managed, err := s.managedOperation(&ctx, repo, "labels", "EnsureIssueLabels", labels, nil); managed {
		return err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return err
	}
	return s.ensureIssueLabels(ctx, repo, token, labels)
}

func (s *GitHubService) ensureIssueLabels(ctx context.Context, repo *GitHubRepoRef, token string, labels []string) error {
	for _, label := range labels {
		endpoint := fmt.Sprintf("%s/repos/%s/%s/labels/%s", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), url.PathEscape(label))
		req, err := s.newGitHubJSONRequest(ctx, http.MethodGet, endpoint, token, nil)
		if err != nil {
			return err
		}
		if err := s.doGitHubJSON(req, nil); err == nil {
			continue
		} else if !isGitHubNotFoundError(err) {
			return fmt.Errorf("checking GitHub label %q: %w", label, err)
		}

		createEndpoint := fmt.Sprintf("%s/repos/%s/%s/labels", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
		createReq, err := s.newGitHubJSONRequest(ctx, http.MethodPost, createEndpoint, token, map[string]any{"name": label, "color": "ededed"})
		if err != nil {
			return err
		}
		if err := s.doGitHubJSON(createReq, nil); err != nil {
			if !isGitHubAlreadyExistsError(err) {
				return fmt.Errorf("creating GitHub label %q: %w", label, err)
			}
			verifyReq, reqErr := s.newGitHubJSONRequest(ctx, http.MethodGet, endpoint, token, nil)
			if reqErr != nil {
				return reqErr
			}
			if verifyErr := s.doGitHubJSON(verifyReq, nil); verifyErr != nil {
				return fmt.Errorf("verifying concurrently created GitHub label %q: %w", label, verifyErr)
			}
		}
	}
	return nil
}

func (s *GitHubService) CreateIssue(ctx context.Context, repo *GitHubRepoRef, createReq GitHubCreateIssueRequest) (*GitHubIssue, error) {
	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	createReq.Title = strings.TrimSpace(createReq.Title)
	if createReq.Title == "" {
		return nil, fmt.Errorf("issue title is required")
	}

	labels, err := cleanGitHubIssueLabels(createReq.Labels)
	if err != nil {
		return nil, err
	}
	createReq.Labels = labels
	createReq.Assignees = cleanGitHubStringList(createReq.Assignees)
	var response *GitHubIssue
	if managed, err := s.managedOperation(&ctx, repo, "create_issue", "CreateIssue", createReq, &response); managed {
		return response, err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return nil, err
	}

	if createReq.EnsureLabels {
		if err := s.ensureIssueLabels(ctx, repo, token, labels); err != nil {
			return nil, fmt.Errorf("ensuring GitHub issue labels: %w", err)
		}
	}
	payload := map[string]any{"title": createReq.Title}
	if strings.TrimSpace(createReq.Body) != "" {
		payload["body"] = createReq.Body
	}
	if len(labels) > 0 {
		payload["labels"] = labels
	}
	if assignees := cleanGitHubStringList(createReq.Assignees); len(assignees) > 0 {
		payload["assignees"] = assignees
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	req, err := s.newGitHubJSONRequest(ctx, http.MethodPost, endpoint, token, payload)
	if err != nil {
		return nil, err
	}

	if err := markIssueDispatch(ctx); err != nil {
		return nil, err
	}
	var raw githubIssueAPI
	if err := s.doGitHubJSON(req, &raw); err != nil {
		return nil, err
	}
	issue := raw.toIssue()
	return &issue, nil
}

func (s *GitHubService) GetIssue(ctx context.Context, repo *GitHubRepoRef, issueNumber int) (*GitHubIssue, error) {
	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	if issueNumber <= 0 {
		return nil, fmt.Errorf("issue number is required")
	}

	var response *GitHubIssue
	if managed, err := s.managedOperation(&ctx, repo, "read", "GetIssue", []any{issueNumber}, &response); managed {
		return response, err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), issueNumber)
	req, err := s.newGitHubJSONRequest(ctx, http.MethodGet, endpoint, token, nil)
	if err != nil {
		return nil, err
	}

	var raw githubIssueAPI
	if err := s.doGitHubJSON(req, &raw); err != nil {
		return nil, err
	}
	issue := raw.toIssue()
	return &issue, nil
}

func (s *GitHubService) CommentOnIssue(ctx context.Context, repo *GitHubRepoRef, issueNumber int, bodyText string) error {
	if repo == nil {
		return fmt.Errorf("repository reference is required")
	}
	if issueNumber <= 0 {
		return fmt.Errorf("issue number is required")
	}
	bodyText = strings.TrimSpace(bodyText)
	if bodyText == "" {
		return fmt.Errorf("comment body is required")
	}

	if managed, err := s.managedOperation(&ctx, repo, "comment", "CommentOnIssue", []any{issueNumber, bodyText}, nil); managed {
		return err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), issueNumber)
	req, err := s.newGitHubJSONRequest(ctx, http.MethodPost, endpoint, token, map[string]string{"body": bodyText})
	if err != nil {
		return err
	}
	return s.doGitHubJSON(req, nil)
}

func (s *GitHubService) ListPullRequestFeedback(ctx context.Context, repo *GitHubRepoRef, prNumber int) ([]GitHubPullRequestFeedback, error) {
	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	if prNumber <= 0 {
		return nil, fmt.Errorf("pull request number is required")
	}
	var response []GitHubPullRequestFeedback
	if managed, err := s.managedOperation(&ctx, repo, "forward_feedback", "ListPullRequestFeedback", prNumber, &response); managed {
		return response, err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return nil, err
	}

	type sourceResult struct {
		index    int
		feedback []GitHubPullRequestFeedback
		err      error
	}
	feedbackCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan sourceResult, 3)
	sources := []func(context.Context) ([]GitHubPullRequestFeedback, error){
		func(ctx context.Context) ([]GitHubPullRequestFeedback, error) {
			return s.listPullRequestIssueComments(ctx, token, repo, prNumber)
		},
		func(ctx context.Context) ([]GitHubPullRequestFeedback, error) {
			return s.listPullRequestReviews(ctx, token, repo, prNumber)
		},
		func(ctx context.Context) ([]GitHubPullRequestFeedback, error) {
			return s.listPullRequestReviewComments(ctx, token, repo, prNumber)
		},
	}
	for index, source := range sources {
		go func() {
			feedback, err := source(feedbackCtx)
			results <- sourceResult{index: index, feedback: feedback, err: err}
		}()
	}

	feedbackBySource := make([][]GitHubPullRequestFeedback, len(sources))
	for range sources {
		result := <-results
		if result.err != nil {
			cancel()
			return nil, result.err
		}
		feedbackBySource[result.index] = result.feedback
	}

	var feedback []GitHubPullRequestFeedback
	for _, sourceFeedback := range feedbackBySource {
		feedback = append(feedback, sourceFeedback...)
	}
	sort.SliceStable(feedback, func(i, j int) bool {
		return feedback[i].CreatedAt.Before(feedback[j].CreatedAt)
	})
	return feedback, nil
}

func (s *GitHubService) listPullRequestIssueComments(ctx context.Context, token string, repo *GitHubRepoRef, prNumber int) ([]GitHubPullRequestFeedback, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments?per_page=100", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), prNumber)
	raw, err := getPaginatedGitHubJSON[githubIssueCommentAPI](ctx, s, token, endpoint, "")
	if err != nil {
		return nil, err
	}
	out := make([]GitHubPullRequestFeedback, 0, len(raw))
	for _, item := range raw {
		out = append(out, item.toFeedback())
	}
	return out, nil
}

func (s *GitHubService) listPullRequestReviews(ctx context.Context, token string, repo *GitHubRepoRef, prNumber int) ([]GitHubPullRequestFeedback, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews?per_page=100", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), prNumber)
	raw, err := getPaginatedGitHubJSON[githubPullRequestReviewAPI](ctx, s, token, endpoint, "")
	if err != nil {
		return nil, err
	}
	out := make([]GitHubPullRequestFeedback, 0, len(raw))
	for _, item := range raw {
		if fb := item.toFeedback(); strings.TrimSpace(fb.Body) != "" || strings.TrimSpace(fb.State) != "" {
			out = append(out, fb)
		}
	}
	return out, nil
}

func (s *GitHubService) listPullRequestReviewComments(ctx context.Context, token string, repo *GitHubRepoRef, prNumber int) ([]GitHubPullRequestFeedback, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/comments?per_page=100", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), prNumber)
	raw, err := getPaginatedGitHubJSON[githubPullRequestReviewCommentAPI](ctx, s, token, endpoint, "")
	if err != nil {
		return nil, err
	}
	out := make([]GitHubPullRequestFeedback, 0, len(raw))
	for _, item := range raw {
		out = append(out, item.toFeedback())
	}
	return out, nil
}

func (s *GitHubService) AddLabelsToIssue(ctx context.Context, repo *GitHubRepoRef, issueNumber int, labels []string) error {
	if repo == nil {
		return fmt.Errorf("repository reference is required")
	}
	if issueNumber <= 0 {
		return fmt.Errorf("issue number is required")
	}
	cleaned, err := cleanGitHubIssueLabels(labels)
	if err != nil {
		return err
	}
	if len(cleaned) == 0 {
		return fmt.Errorf("at least one label is required")
	}

	if managed, err := s.managedOperation(&ctx, repo, "labels", "AddLabelsToIssue", []any{issueNumber, cleaned}, nil); managed {
		return err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/labels", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), issueNumber)
	req, err := s.newGitHubJSONRequest(ctx, http.MethodPost, endpoint, token, map[string][]string{"labels": cleaned})
	if err != nil {
		return err
	}
	return s.doGitHubJSON(req, nil)
}

func (s *GitHubService) CloseIssue(ctx context.Context, repo *GitHubRepoRef, issueNumber int) error {
	if repo == nil {
		return fmt.Errorf("repository reference is required")
	}
	if issueNumber <= 0 {
		return fmt.Errorf("issue number is required")
	}

	if managed, err := s.managedOperation(&ctx, repo, "close", "CloseIssue", issueNumber, nil); managed {
		return err
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), issueNumber)
	req, err := s.newGitHubJSONRequest(ctx, http.MethodPatch, endpoint, token, map[string]string{"state": "closed"})
	if err != nil {
		return err
	}
	return s.doGitHubJSON(req, nil)
}

func (s *GitHubService) GetAuthenticatedUser(ctx context.Context) (*GitHubAuthenticatedUser, error) {
	return s.getAuthenticatedUser(ctx, nil)
}

func (s *GitHubService) GetAuthenticatedUserForRepo(ctx context.Context, repo *GitHubRepoRef) (*GitHubAuthenticatedUser, error) {
	var response *GitHubAuthenticatedUser
	if managed, err := s.managedOperation(&ctx, repo, "read", "GetAuthenticatedUserForRepo", []any{}, &response); managed {
		return response, err
	}

	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	return s.getAuthenticatedUser(ctx, repo)
}

func (s *GitHubService) getAuthenticatedUser(ctx context.Context, repo *GitHubRepoRef) (*GitHubAuthenticatedUser, error) {
	apiBaseURL := githubAPIBaseURLForRepo(repo, s.apiBaseURL)
	appCfg, err := s.getAppConfig(ctx)
	if err != nil {
		return nil, err
	}
	mode, err := s.resolveAuthMode(ctx, appCfg)
	if err != nil {
		return nil, err
	}
	if mode == GitHubAuthModeApp {
		if s.settingsRepo == nil {
			return nil, fmt.Errorf("settings repository not configured")
		}
		useGlobalAppLoginCache := selectedGitHub(ctx) == nil && ctx.Value(githubBoundKey{}) == nil && (repo == nil || strings.TrimSpace(repo.APIBaseURL) == "")
		login := ""
		if useGlobalAppLoginCache {
			login, err = s.settingsRepo.Get(ctx, githubSettingAccountLogin)
			if err != nil {
				return nil, err
			}
			login = strings.TrimSpace(login)
		}
		if login == "" {
			installationID, err := s.installationID(ctx)
			if err != nil {
				return nil, err
			}
			var accountType string
			login, accountType, err = s.fetchInstallationAccountMetadataAt(ctx, apiBaseURL, strings.TrimSpace(installationID))
			if err != nil {
				return nil, err
			}
			login = strings.TrimSpace(login)
			if useGlobalAppLoginCache {
				_ = s.settingsRepo.Set(ctx, githubSettingAccountLogin, login)
				_ = s.settingsRepo.Set(ctx, githubSettingAccountType, strings.TrimSpace(accountType))
			}
		}
		if login == "" {
			return nil, fmt.Errorf("github app account login is unavailable")
		}
		return &GitHubAuthenticatedUser{Login: login, Source: GitHubAuthModeApp}, nil
	}

	if s.personalConnections != nil && (repo == nil || strings.TrimSpace(repo.APIBaseURL) == "") {
		c, err := s.PersonalConnection(ctx)
		if err != nil {
			return nil, err
		}
		apiBaseURL, err = personalGitHubAPIEndpoint(c.APIEndpoint)
		if err != nil {
			return nil, err
		}
	}
	useGlobalPATLoginCache := s.personalConnections == nil && (repo == nil || strings.TrimSpace(repo.APIBaseURL) == "")
	if useGlobalPATLoginCache && s.settingsRepo != nil {
		stored, err := s.settingsRepo.Get(ctx, GitHubSettingPATUserLogin)
		if err != nil {
			return nil, err
		}
		if login := strings.TrimSpace(stored); login != "" {
			return &GitHubAuthenticatedUser{Login: login, Source: GitHubAuthModePAT}, nil
		}
	}

	token, err := s.createOperationAccessToken(ctx, apiBaseURL)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/user", apiBaseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	s.applyGitHubHeaders(req, token)

	var resp struct {
		Login string `json:"login"`
	}
	if err := s.doGitHubJSON(req, &resp); err != nil {
		return nil, err
	}
	login := strings.TrimSpace(resp.Login)
	if login == "" {
		return nil, fmt.Errorf("github authenticated user login is unavailable")
	}
	if useGlobalPATLoginCache && s.settingsRepo != nil {
		_ = s.settingsRepo.Set(ctx, GitHubSettingPATUserLogin, login)
	}
	return &GitHubAuthenticatedUser{Login: login, Source: GitHubAuthModePAT}, nil
}

func (s *GitHubService) getPATAuthenticatedUserForRepo(ctx context.Context, repo *GitHubRepoRef) (*GitHubAuthenticatedUser, error) {
	appCfg, err := s.getAppConfig(ctx)
	if err != nil {
		return nil, err
	}
	mode, err := s.resolveAuthMode(ctx, appCfg)
	if err != nil {
		return nil, err
	}
	if mode == GitHubAuthModeApp {
		return &GitHubAuthenticatedUser{Source: GitHubAuthModeApp}, nil
	}
	baseURL := githubAPIBaseURLForRepo(repo, s.apiBaseURL)
	token, err := s.createOperationAccessToken(ctx, baseURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/user", nil)
	if err != nil {
		return nil, err
	}
	s.applyGitHubHeaders(req, token)
	var resp struct {
		Login string `json:"login"`
	}
	if err := s.doGitHubJSON(req, &resp); err != nil {
		return nil, err
	}
	if strings.TrimSpace(resp.Login) == "" {
		return nil, fmt.Errorf("github authenticated user login is unavailable")
	}
	return &GitHubAuthenticatedUser{Login: strings.TrimSpace(resp.Login), Source: GitHubAuthModePAT}, nil
}

func (s *GitHubService) ListAssignedIssues(ctx context.Context, repo *GitHubRepoRef, assignee string) ([]GitHubIssue, error) {
	var response []GitHubIssue
	if managed, err := s.managedOperation(&ctx, repo, "read", "ListAssignedIssues", []any{assignee}, &response); managed {
		return response, err
	}

	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	assignee = strings.TrimSpace(assignee)
	if assignee == "" {
		return nil, fmt.Errorf("assignee is required")
	}

	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return nil, err
	}
	return s.listAssignedIssuesWithToken(ctx, repo, assignee, token)
}

func (s *GitHubService) ListAuthenticatedAssignedIssues(ctx context.Context, repo *GitHubRepoRef) (*GitHubAuthenticatedUser, []GitHubIssue, error) {
	var response struct {
		First  *GitHubAuthenticatedUser
		Second []GitHubIssue
	}
	if managed, err := s.managedOperation(&ctx, repo, "read", "ListAuthenticatedAssignedIssues", []any{}, &response); managed {
		return response.First, response.Second, err
	}

	user, token, err := s.authenticatedPATUserAndToken(ctx, repo, "github_list_my_assigned_issues")
	if err != nil {
		return nil, nil, err
	}
	issues, err := s.listAssignedIssuesWithToken(ctx, repo, user.Login, token)
	if err != nil {
		return nil, nil, err
	}
	return user, issues, nil
}

func (s *GitHubService) ListAuthenticatedCreatedIssues(ctx context.Context, repo *GitHubRepoRef) (*GitHubAuthenticatedUser, []GitHubIssue, error) {
	var response struct {
		First  *GitHubAuthenticatedUser
		Second []GitHubIssue
	}
	if managed, err := s.managedOperation(&ctx, repo, "read", "ListAuthenticatedCreatedIssues", []any{}, &response); managed {
		return response.First, response.Second, err
	}

	user, token, err := s.authenticatedPATUserAndToken(ctx, repo, "github_list_existing_automation_issues")
	if err != nil {
		return nil, nil, err
	}
	issues, err := s.listCreatedIssuesWithToken(ctx, repo, user.Login, token)
	if err != nil {
		return nil, nil, err
	}
	return user, issues, nil
}

func (s *GitHubService) authenticatedPATUserAndToken(ctx context.Context, repo *GitHubRepoRef, toolName string) (*GitHubAuthenticatedUser, string, error) {
	var user *GitHubAuthenticatedUser
	var err error
	if repo != nil && strings.TrimSpace(repo.APIBaseURL) != "" {
		user, err = s.getPATAuthenticatedUserForRepo(ctx, repo)
	} else {
		user, err = s.GetAuthenticatedUser(ctx)
	}
	if err != nil {
		return nil, "", err
	}
	if user.Source == GitHubAuthModeApp {
		return nil, "", fmt.Errorf("%s requires a PAT user token; GitHub App installations can be installed on organizations and do not identify a single issue creator account", toolName)
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return nil, "", err
	}
	return user, token, nil
}

func (s *GitHubService) listAssignedIssuesWithToken(ctx context.Context, repo *GitHubRepoRef, assignee, token string) ([]GitHubIssue, error) {
	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	assignee = strings.TrimSpace(assignee)
	if assignee == "" {
		return nil, fmt.Errorf("assignee is required")
	}

	query := url.Values{}
	query.Set("state", "open")
	query.Set("assignee", assignee)
	query.Set("per_page", "100")
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues?%s", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), query.Encode())
	return s.listIssuesWithToken(ctx, repo, token, endpoint)
}

func (s *GitHubService) listCreatedIssuesWithToken(ctx context.Context, repo *GitHubRepoRef, creator, token string) ([]GitHubIssue, error) {
	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	creator = strings.TrimSpace(creator)
	if creator == "" {
		return nil, fmt.Errorf("creator is required")
	}

	query := url.Values{}
	query.Set("state", "all")
	query.Set("creator", creator)
	query.Set("sort", "created")
	query.Set("direction", "desc")
	query.Set("per_page", "100")
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues?%s", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), query.Encode())
	return s.listIssuesWithToken(ctx, repo, token, endpoint)
}

func (s *GitHubService) listIssuesWithToken(ctx context.Context, repo *GitHubRepoRef, token, endpoint string) ([]GitHubIssue, error) {
	raw, err := getPaginatedGitHubJSON[githubIssueAPI](ctx, s, token, endpoint, "")
	if err != nil {
		return nil, err
	}

	issues := make([]GitHubIssue, 0, len(raw))
	for _, item := range raw {
		if item.PullRequest != nil {
			continue
		}
		issues = append(issues, item.toIssue())
	}
	return issues, nil
}

func (s *GitHubService) FindPullRequestForIssue(ctx context.Context, repo *GitHubRepoRef, issueNumber int) (*GitHubPullRequest, error) {
	var response *GitHubPullRequest
	if managed, err := s.managedOperation(&ctx, repo, "read", "FindPullRequestForIssue", []any{issueNumber}, &response); managed {
		return response, err
	}

	if repo == nil {
		return nil, fmt.Errorf("repository reference is required")
	}
	if issueNumber <= 0 {
		return nil, fmt.Errorf("issue number is required")
	}

	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/timeline?per_page=100", githubAPIBaseURLForRepo(repo, s.apiBaseURL), url.PathEscape(repo.Owner), url.PathEscape(repo.Name), issueNumber)
	events, err := getPaginatedGitHubJSON[githubIssueTimelineEventAPI](ctx, s, token, endpoint, "application/vnd.github.mockingbird-preview+json")
	if err != nil {
		return nil, err
	}

	for _, event := range events {
		if event.Source.Issue.PullRequest == nil || event.Source.Issue.Number <= 0 {
			continue
		}
		return &GitHubPullRequest{
			Number: event.Source.Issue.Number,
			URL:    strings.TrimSpace(event.Source.Issue.HTMLURL),
			State:  strings.TrimSpace(event.Source.Issue.State),
		}, nil
	}
	return nil, nil
}

func (s *GitHubService) ListAssignedIssuesWithPullRequests(ctx context.Context, repo *GitHubRepoRef, assignee string) ([]GitHubIssueWithPullRequest, error) {
	var response []GitHubIssueWithPullRequest
	if managed, err := s.managedOperation(&ctx, repo, "read", "ListAssignedIssuesWithPullRequests", []any{assignee}, &response); managed {
		return response, err
	}

	issues, err := s.ListAssignedIssues(ctx, repo, assignee)
	if err != nil {
		return nil, err
	}
	items := make([]GitHubIssueWithPullRequest, 0, len(issues))
	for _, issue := range issues {
		pr, err := s.FindPullRequestForIssue(ctx, repo, issue.Number)
		if err != nil {
			return nil, err
		}
		if pr == nil {
			continue
		}
		items = append(items, GitHubIssueWithPullRequest{Issue: issue, PullRequest: *pr})
	}
	return items, nil
}

func cleanGitHubIssueLabels(items []string) ([]string, error) {
	labels := cleanGitHubStringList(items)
	for _, label := range labels {
		if strings.HasPrefix(strings.ToLower(label), "openvibely:") {
			return nil, fmt.Errorf("GitHub issue labels must not use the openvibely: prefix: %s", label)
		}
	}
	return labels, nil
}

func cleanGitHubStringList(items []string) []string {
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

type githubIssueCommentAPI struct {
	ID        int64     `json:"id"`
	NodeID    string    `json:"node_id"`
	URL       string    `json:"html_url"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
	User      struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

func (c githubIssueCommentAPI) toFeedback() GitHubPullRequestFeedback {
	return GitHubPullRequestFeedback{
		Kind:         "issue_comment",
		ID:           strconv.FormatInt(c.ID, 10),
		NodeID:       strings.TrimSpace(c.NodeID),
		AuthorUserID: c.User.ID,
		AuthorLogin:  strings.TrimSpace(c.User.Login),
		AuthorType:   strings.TrimSpace(c.User.Type),
		Body:         c.Body,
		URL:          strings.TrimSpace(c.URL),
		CreatedAt:    c.CreatedAt,
	}
}

type githubPullRequestReviewAPI struct {
	ID          int64     `json:"id"`
	NodeID      string    `json:"node_id"`
	URL         string    `json:"html_url"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submitted_at"`
	User        struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

func (r githubPullRequestReviewAPI) toFeedback() GitHubPullRequestFeedback {
	return GitHubPullRequestFeedback{
		Kind:         "review",
		ID:           strconv.FormatInt(r.ID, 10),
		NodeID:       strings.TrimSpace(r.NodeID),
		AuthorUserID: r.User.ID,
		AuthorLogin:  strings.TrimSpace(r.User.Login),
		AuthorType:   strings.TrimSpace(r.User.Type),
		Body:         r.Body, URL: strings.TrimSpace(r.URL),
		State:     strings.TrimSpace(r.State),
		CreatedAt: r.SubmittedAt,
	}
}

type githubPullRequestReviewCommentAPI struct {
	ID        int64     `json:"id"`
	NodeID    string    `json:"node_id"`
	URL       string    `json:"html_url"`
	Body      string    `json:"body"`
	Path      string    `json:"path"`
	Line      int       `json:"line"`
	CreatedAt time.Time `json:"created_at"`
	User      struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

func (c githubPullRequestReviewCommentAPI) toFeedback() GitHubPullRequestFeedback {
	return GitHubPullRequestFeedback{
		Kind:         "review_comment",
		ID:           strconv.FormatInt(c.ID, 10),
		NodeID:       strings.TrimSpace(c.NodeID),
		AuthorUserID: c.User.ID,
		AuthorLogin:  strings.TrimSpace(c.User.Login),
		AuthorType:   strings.TrimSpace(c.User.Type),
		Body:         c.Body,
		URL:          strings.TrimSpace(c.URL),
		Path:         strings.TrimSpace(c.Path), Line: c.Line,
		CreatedAt: c.CreatedAt,
	}
}

type githubIssueAPI struct {
	Number int     `json:"number"`
	URL    string  `json:"html_url"`
	Title  string  `json:"title"`
	Body   *string `json:"body"`
	State  string  `json:"state"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
	Assignees []struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	} `json:"assignees"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	PullRequest *struct{} `json:"pull_request"`

	completeForTaskCreation bool
}

func (i *githubIssueAPI) UnmarshalJSON(data []byte) error {
	type githubIssueAlias githubIssueAPI
	var parsed githubIssueAlias
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*i = githubIssueAPI(parsed)
	i.completeForTaskCreation = i.Number > 0 && hasGitHubIssueJSONFields(fields, "html_url", "title", "body", "state", "assignees", "labels")
	return nil
}

func hasGitHubIssueJSONFields(fields map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		if _, ok := fields[name]; !ok {
			return false
		}
	}
	return true
}

func (i githubIssueAPI) toIssue() GitHubIssue {
	body := ""
	if i.Body != nil {
		body = *i.Body
	}
	issue := GitHubIssue{
		Number:                        i.Number,
		URL:                           strings.TrimSpace(i.URL),
		Title:                         strings.TrimSpace(i.Title),
		Body:                          body,
		State:                         strings.TrimSpace(i.State),
		UserLogin:                     strings.TrimSpace(i.User.Login),
		Assignees:                     make([]string, 0, len(i.Assignees)),
		Labels:                        make([]string, 0, len(i.Labels)),
		CompleteForTaskCreation:       i.completeForTaskCreation,
		TaskCreationCompletenessKnown: true,
	}
	for _, assignee := range i.Assignees {
		if login := strings.TrimSpace(assignee.Login); login != "" {
			issue.Assignees = append(issue.Assignees, login)
			if assignee.ID > 0 {
				if issue.assigneeIDs == nil {
					issue.assigneeIDs = make(map[string]int64, len(i.Assignees))
				}
				issue.assigneeIDs[strings.ToLower(login)] = assignee.ID
			}
		}
	}
	for _, label := range i.Labels {
		if name := strings.TrimSpace(label.Name); name != "" {
			issue.Labels = append(issue.Labels, name)
		}
	}
	return issue
}

type githubIssueTimelineEventAPI struct {
	Source struct {
		Issue struct {
			Number      int       `json:"number"`
			HTMLURL     string    `json:"html_url"`
			State       string    `json:"state"`
			PullRequest *struct{} `json:"pull_request"`
		} `json:"issue"`
	} `json:"source"`
}

func ParseGitHubRepoURL(raw string) (GitHubRepoRef, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return GitHubRepoRef{}, fmt.Errorf("repository URL is required")
	}

	owner, repo, webAuthority := "", "", "github.com"
	switch {
	case strings.HasPrefix(trimmed, "git@"):
		parts := strings.SplitN(strings.TrimPrefix(trimmed, "git@"), ":", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
			return GitHubRepoRef{}, fmt.Errorf("invalid git remote host")
		}
		webAuthority = strings.ToLower(strings.TrimSpace(parts[0]))
		owner, repo = splitOwnerRepo(parts[1])
	case strings.HasPrefix(strings.ToLower(trimmed), "ssh://"):
		u, err := url.Parse(trimmed)
		if err != nil || u.Hostname() == "" {
			return GitHubRepoRef{}, fmt.Errorf("invalid repository URL")
		}
		webAuthority = strings.ToLower(u.Hostname())
		owner, repo = splitOwnerRepo(strings.TrimPrefix(u.Path, "/"))
	case strings.HasPrefix(strings.ToLower(trimmed), "http://") || strings.HasPrefix(strings.ToLower(trimmed), "https://"):
		u, err := url.Parse(trimmed)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return GitHubRepoRef{}, fmt.Errorf("invalid repository URL")
		}
		webAuthority = canonicalGitHubHTTPSAuthority(u)
		owner, repo = splitOwnerRepo(strings.TrimPrefix(u.Path, "/"))
	default:
		owner, repo = splitOwnerRepo(trimmed)
	}

	if owner == "" || repo == "" {
		return GitHubRepoRef{}, fmt.Errorf("invalid GitHub repository URL")
	}

	htmlURL := fmt.Sprintf("https://%s/%s/%s", webAuthority, owner, repo)
	return GitHubRepoRef{
		Owner:    owner,
		Name:     repo,
		FullName: owner + "/" + repo,
		CloneURL: htmlURL + ".git",
		HTMLURL:  htmlURL,
	}, nil
}

// ConfigureGitHubRepoEndpoint validates and applies an API endpoint override.
// A blank endpoint uses the public default only for github.com repositories;
// custom repository hosts require an explicit endpoint to avoid credential leakage.
func ConfigureGitHubRepoEndpoint(repo *GitHubRepoRef, raw string) error {
	if repo == nil {
		return fmt.Errorf("repository reference is required")
	}
	repoURL, err := url.Parse(repo.HTMLURL)
	if err != nil || repoURL.Hostname() == "" {
		return fmt.Errorf("repository URL has no valid host")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if !isDefaultHTTPSAuthority(repoURL, "github.com") {
			return fmt.Errorf("custom repository host requires a configured GitHub API endpoint")
		}
		repo.APIBaseURL = ""
		return nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("GitHub API endpoint must be an HTTPS URL without credentials, query parameters, or fragments")
	}
	if isDefaultHTTPSAuthority(repoURL, "github.com") && isDefaultHTTPSAuthority(u, "api.github.com") && strings.Trim(u.Path, "/") == "" {
		repo.APIBaseURL = ""
		return nil
	}
	if !strings.EqualFold(repoURL.Hostname(), u.Hostname()) {
		return fmt.Errorf("GitHub API endpoint host must match the repository host")
	}
	u.Path = strings.TrimRight(u.EscapedPath(), "/")
	u.RawPath = ""
	repo.APIBaseURL = strings.TrimRight(u.String(), "/")
	return nil
}

// ConfigureGitHubRepoEndpointForProject applies a project's endpoint to an explicitly
// selected repository on the same parsed host. Custom-host repositories require an
// explicit endpoint so credentials are never sent to the public GitHub API by default.
func ConfigureGitHubRepoEndpointForProject(repo *GitHubRepoRef, repoURL, projectRepoURL, rawEndpoint string) error {
	if repo == nil {
		return fmt.Errorf("repository reference is required")
	}
	target, err := ParseGitHubRepoURL(repoURL)
	if err != nil {
		return err
	}
	targetURL, err := url.Parse(target.HTMLURL)
	if err != nil || targetURL.Hostname() == "" {
		return fmt.Errorf("repository URL has no valid host")
	}

	if strings.TrimSpace(rawEndpoint) == "" {
		if !isDefaultHTTPSAuthority(targetURL, "github.com") {
			return fmt.Errorf("custom repository host requires a configured GitHub API endpoint")
		}
		repo.APIBaseURL = ""
		return nil
	}

	projectRepo, err := ParseGitHubRepoURL(projectRepoURL)
	if err != nil {
		return fmt.Errorf("project repository URL is required to scope the GitHub API endpoint: %w", err)
	}
	projectURL, err := url.Parse(projectRepo.HTMLURL)
	if err != nil || projectURL.Hostname() == "" {
		return fmt.Errorf("project repository URL has no valid host")
	}
	if !sameHTTPSAuthority(targetURL, projectURL) {
		return fmt.Errorf("explicit repository host must match the project repository host configured for the GitHub API endpoint")
	}
	if err := ConfigureGitHubRepoEndpoint(&target, rawEndpoint); err != nil {
		return err
	}
	repo.APIBaseURL = target.APIBaseURL
	return nil
}

func canonicalGitHubHTTPSAuthority(u *url.URL) string {
	hostname := strings.ToLower(u.Hostname())
	if strings.Contains(hostname, ":") {
		hostname = "[" + hostname + "]"
	}
	if strings.EqualFold(u.Scheme, "https") {
		if port := u.Port(); port != "" && port != "443" {
			return hostname + ":" + port
		}
	}
	return hostname
}

func sameHTTPSAuthority(left, right *url.URL) bool {
	if left == nil || right == nil || !strings.EqualFold(left.Scheme, "https") || !strings.EqualFold(right.Scheme, "https") || !strings.EqualFold(left.Hostname(), right.Hostname()) {
		return false
	}
	leftPort, rightPort := left.Port(), right.Port()
	if leftPort == "" {
		leftPort = "443"
	}
	if rightPort == "" {
		rightPort = "443"
	}
	return leftPort == rightPort
}

func isDefaultHTTPSAuthority(u *url.URL, hostname string) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "https") || !strings.EqualFold(u.Hostname(), hostname) {
		return false
	}
	port := u.Port()
	return port == "" || port == "443"
}

func githubAPIBaseURLForRepo(repo *GitHubRepoRef, fallback string) string {
	if repo != nil && strings.TrimSpace(repo.APIBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(repo.APIBaseURL), "/")
	}
	if strings.TrimSpace(fallback) == "" {
		return defaultGitHubAPIBaseURL
	}
	return strings.TrimRight(strings.TrimSpace(fallback), "/")
}

func splitOwnerRepo(path string) (string, string) {
	path = strings.TrimSpace(path)
	path = strings.Trim(path, "/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return "", ""
	}
	owner := strings.TrimSpace(parts[0])
	repo := strings.TrimSpace(parts[1])
	repo = strings.TrimSuffix(repo, ".git")
	if owner == "" || repo == "" {
		return "", ""
	}
	return owner, repo
}

func (s *GitHubService) fetchInstallationAccountMetadata(ctx context.Context, installationID string) (string, string, error) {
	return s.fetchInstallationAccountMetadataAt(ctx, s.apiBaseURL, installationID)
}

func (s *GitHubService) fetchInstallationAccountMetadataAt(ctx context.Context, apiBaseURL, installationID string) (string, string, error) {
	appJWT, err := s.generateAppJWT(ctx)
	if err != nil {
		return "", "", err
	}

	endpoint := fmt.Sprintf("%s/app/installations/%s", strings.TrimRight(apiBaseURL, "/"), installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", err
	}
	s.applyGitHubHeaders(req, appJWT)

	var resp struct {
		Account struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"account"`
	}
	if err := s.doGitHubJSON(req, &resp); err != nil {
		return "", "", err
	}
	return resp.Account.Login, resp.Account.Type, nil
}

func (s *GitHubService) createOperationAccessToken(ctx context.Context, apiBaseURL string) (string, error) {
	token, _, err := s.createOperationAccessTokenWithMode(ctx, apiBaseURL)
	return token, err
}

// createOperationAccessTokenWithMode also returns the resolved auth mode so callers
// can branch on App vs PAT without repeating the mode lookup.
func (s *GitHubService) createOperationAccessTokenWithMode(ctx context.Context, apiBaseURL string) (string, string, error) {
	if err := checkTaskGitGrant(ctx); err != nil {
		return "", "", err
	}
	if n := selectedGitHub(ctx); n != nil && n.API != apiBaseURL {
		return "", "", channel.ErrUnavailable
	}
	if bound, ok := ctx.Value(githubBoundKey{}).(githubBound); ok {
		if bound.api != apiBaseURL {
			return "", "", channel.ErrUnavailable
		}
		if bound.installation == "" {
			return bound.token, GitHubAuthModePAT, nil
		}
	}
	appCfg, err := s.getAppConfig(ctx)
	if err != nil {
		return "", "", err
	}
	mode, err := s.resolveAuthMode(ctx, appCfg)
	if err != nil {
		return "", "", err
	}
	if mode == GitHubAuthModePAT {
		if s.personalConnections != nil {
			c, err := s.PersonalConnection(ctx)
			if err != nil {
				return "", "", err
			}
			expected, err := personalGitHubAPIEndpoint(c.APIEndpoint)
			if err != nil {
				return "", "", err
			}
			if strings.TrimRight(apiBaseURL, "/") != expected {
				return "", "", fmt.Errorf("your GitHub connection is configured for a different server")
			}
		}
		pat, err := s.getPAT(ctx)
		if err != nil {
			return "", "", err
		}
		if strings.TrimSpace(pat) == "" {
			return "", "", fmt.Errorf("github personal access token is not configured")
		}
		return strings.TrimSpace(pat), GitHubAuthModePAT, nil
	}
	token, err := s.createInstallationAccessToken(ctx, apiBaseURL)
	return token, GitHubAuthModeApp, err
}

func (s *GitHubService) createInstallationAccessToken(ctx context.Context, apiBaseURL string) (string, error) {
	if s.settingsRepo == nil {
		return "", fmt.Errorf("settings repository not configured")
	}
	installationID, err := s.installationID(ctx)
	if err != nil {
		return "", err
	}
	installationID = strings.TrimSpace(installationID)
	if installationID == "" {
		return "", fmt.Errorf("github is not connected")
	}

	appJWT, err := s.generateAppJWT(ctx)
	if err != nil {
		return "", err
	}

	endpoint := fmt.Sprintf("%s/app/installations/%s/access_tokens", strings.TrimRight(apiBaseURL, "/"), installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", err
	}
	s.applyGitHubHeaders(req, appJWT)
	req.Header.Set("Content-Type", "application/json")

	var tokenResp struct {
		Token string `json:"token"`
	}
	if err := s.doGitHubJSON(req, &tokenResp); err != nil {
		return "", err
	}
	if strings.TrimSpace(tokenResp.Token) == "" {
		return "", fmt.Errorf("received empty installation token")
	}
	return tokenResp.Token, nil
}

func (s *GitHubService) cloneProjectRepo(ctx context.Context, tokenCloneURL, localCloneURL, destPath, apiBaseURL string) error {
	if n := selectedGitHub(ctx); n != nil {
		repo, err := ParseGitHubRepoURL(tokenCloneURL)
		if err != nil || n.configure(&repo) != nil {
			return channel.ErrUnavailable
		}
	}
	token, tokenErr := s.createOperationAccessToken(ctx, apiBaseURL)
	if tokenErr == nil {
		return s.cloneWithToken(ctx, tokenCloneURL, destPath, token)
	}

	if selectedGitHub(ctx) != nil || gitidentity.Configured(s.GitContext(ctx)) {
		return fmt.Errorf("configure your GitHub connection before cloning: %w", tokenErr)
	}
	if err := s.cloneWithLocalGit(ctx, localCloneURL, destPath); err != nil {
		if shouldIncludeGitHubAuthUnavailableContext(err) {
			return fmt.Errorf("cloning repository with local git CLI fallback after GitHub auth was unavailable (%v): %w", tokenErr, err)
		}
		return err
	}
	return nil
}

func (s *GitHubService) runGitWithToken(ctx context.Context, dir, token, remote string, args ...string) ([]byte, error) {
	if b, ok := ctx.Value(githubBoundKey{}).(githubBound); ok && !strings.EqualFold(remote, "https://"+b.action.Target+".git") {
		return nil, channel.ErrUnavailable
	}
	if err := s.checkBoundRequest(ctx, nil); err != nil {
		return nil, err
	}
	if err := checkTaskGitGrant(ctx); err != nil {
		return nil, err
	}
	return s.runGit(ctx, dir, gitHubTokenEnvForURL(token, remote), args...)
}

func (s *GitHubService) cloneWithToken(ctx context.Context, cloneURL, destPath, token string) error {
	if _, err := s.runGitWithToken(ctx, "", token, cloneURL, "clone", cloneURL, destPath); err != nil {
		return fmt.Errorf("cloning repository: %w", err)
	}
	return nil
}

func (s *GitHubService) cloneWithLocalGit(ctx context.Context, cloneURL, destPath string) error {
	if _, err := s.runGit(ctx, "", localGitCloneEnv(), "clone", cloneURL, destPath); err != nil {
		return fmt.Errorf("local git clone failed: %w", err)
	}
	return nil
}

func localGitCloneEnv() []string {
	return []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=true",
		"SSH_ASKPASS=true",
	}
}

func localGitCloneURL(rawRepoURL, fallback string) string {
	trimmed := strings.TrimSpace(rawRepoURL)
	if trimmed == "" {
		return fallback
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(trimmed, "git@") || strings.HasPrefix(lower, "ssh://") || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return trimmed
	}
	return fallback
}

func shouldIncludeGitHubAuthUnavailableContext(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	credentialFragments := []string{
		"authentication",
		"authenticate",
		"authorization",
		"authorized",
		"permission denied",
		"access denied",
		"could not read username",
		"terminal prompts disabled",
		"repository not found",
		"not found",
		"executable file not found",
		"command not found",
		"no such file or directory",
	}
	for _, fragment := range credentialFragments {
		if strings.Contains(msg, fragment) {
			return true
		}
	}
	return false
}

// GitAuthEnvForRepo returns git CLI environment variables needed to authenticate
// remote git operations for a GitHub-backed repo. Returns nil when repo/auth is unavailable.
func (s *GitHubService) GitAuthEnvForRepo(ctx context.Context, repoPath string) []string {
	return s.gitAuthEnvForRemote(ctx, repoPath, "")
}

func (s *GitHubService) gitAuthEnvForRemote(ctx context.Context, repoPath, remote string) []string {
	if strings.TrimSpace(repoPath) == "" {
		return nil
	}
	var repo *GitHubRepoRef
	var err error
	if remote == "" {
		repo, err = s.ResolveRepo(ctx, "", repoPath)
	} else {
		repo, _, err = s.resolveNamedRemotes(ctx, repoPath, []string{remote})
	}
	if err != nil {
		return nil
	}
	token, err := s.createOperationAccessToken(ctx, githubAPIBaseURLForRepo(repo, s.apiBaseURL))
	if err != nil || strings.TrimSpace(token) == "" {
		return nil
	}
	return gitHubTokenEnvForURL(token, repo.HTMLURL)
}

func gitHubTokenEnvForURL(token, rawURL string) []string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return localGitCloneEnv()
	}
	auth := "x-access-token:" + token
	basicToken := base64.StdEncoding.EncodeToString([]byte(auth))
	extraHeader := "AUTHORIZATION: Basic " + basicToken
	return []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http." + u.Scheme + "://" + u.Host + "/.extraheader",
		"GIT_CONFIG_VALUE_0=" + extraHeader,
	}
}

func (s *GitHubService) IsManagedProjectRepo(ctx context.Context, projectID, repoPath string) (bool, error) {
	root := strings.TrimSpace(s.projectRepoRoot)
	if s.settingsRepo != nil {
		settingRoot, err := s.settingsRepo.Get(ctx, GitHubSettingProjectRepoRoot)
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(settingRoot) != "" {
			root = strings.TrimSpace(settingRoot)
		}
	}
	if root == "" {
		root = "./repos"
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false, err
	}
	repoAbs, err := filepath.Abs(strings.TrimSpace(repoPath))
	if err != nil {
		return false, err
	}
	return repoAbs == filepath.Join(rootAbs, projectID), nil
}

func (s *GitHubService) ensureRepoRoot(ctx context.Context) (string, error) {
	root := strings.TrimSpace(s.projectRepoRoot)
	if s.settingsRepo != nil {
		if settingRoot, err := s.settingsRepo.Get(ctx, GitHubSettingProjectRepoRoot); err == nil && strings.TrimSpace(settingRoot) != "" {
			root = strings.TrimSpace(settingRoot)
		}
	}
	if root == "" {
		root = "./repos"
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(abs, 0755); err != nil {
		return "", err
	}
	return abs, nil
}

func isPathWithin(baseDir, candidate string) (bool, error) {
	if strings.TrimSpace(baseDir) == "" || strings.TrimSpace(candidate) == "" {
		return false, nil
	}
	baseAbs, err := filepath.Abs(baseDir)
	if err != nil {
		return false, err
	}
	candidateAbs, err := filepath.Abs(candidate)
	if err != nil {
		return false, err
	}
	if candidateAbs == baseAbs {
		return true, nil
	}
	prefix := baseAbs + string(os.PathSeparator)
	return strings.HasPrefix(candidateAbs, prefix), nil
}

func getPaginatedGitHubJSON[T any](ctx context.Context, s *GitHubService, bearerToken, endpoint, accept string) ([]T, error) {
	var items []T
	seen := make(map[string]struct{})
	for next := endpoint; next != ""; {
		if _, ok := seen[next]; ok {
			return nil, fmt.Errorf("GitHub pagination Link cycle detected")
		}
		seen[next] = struct{}{}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, err
		}
		s.applyGitHubHeaders(req, bearerToken)
		if accept != "" {
			req.Header.Set("Accept", accept)
		}

		var page []T
		headers, err := s.doGitHubJSONResponse(req, &page)
		if err != nil {
			return nil, err
		}
		items = append(items, page...)
		next, err = nextGitHubPageURL(headers.Get("Link"), req.URL)
		if err != nil {
			return nil, err
		}
	}
	return items, nil
}

func nextGitHubPageURL(linkHeader string, base *url.URL) (string, error) {
	for _, link := range strings.Split(linkHeader, ",") {
		parts := strings.Split(link, ";")
		if len(parts) < 2 {
			continue
		}
		isNext := false
		for _, param := range parts[1:] {
			name, value, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(name, "rel") {
				for _, relation := range strings.Fields(strings.Trim(value, `"`)) {
					if relation == "next" {
						isNext = true
						break
					}
				}
			}
		}
		if !isNext {
			continue
		}
		target := strings.TrimSpace(parts[0])
		if len(target) < 2 || target[0] != '<' || target[len(target)-1] != '>' {
			return "", fmt.Errorf("invalid GitHub pagination Link header")
		}
		next, err := url.Parse(target[1 : len(target)-1])
		if err != nil {
			return "", fmt.Errorf("invalid GitHub pagination Link header: %w", err)
		}
		resolved := base.ResolveReference(next)
		if !strings.EqualFold(resolved.Scheme, base.Scheme) || !strings.EqualFold(resolved.Host, base.Host) {
			return "", fmt.Errorf("GitHub pagination Link points to a different origin")
		}
		return resolved.String(), nil
	}
	return "", nil
}

func (s *GitHubService) newGitHubJSONRequest(ctx context.Context, method, endpoint, bearerToken string, body any) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, err
	}
	s.applyGitHubHeaders(req, bearerToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (s *GitHubService) applyGitHubHeaders(req *http.Request, bearerToken string) {
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	req.Header.Set("Accept", githubAPIAcceptHeaderValue)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersionHeaderValue)
}

func (s *GitHubService) doGitHubJSON(req *http.Request, target any) error {
	_, err := s.doGitHubJSONResponse(req, target)
	return err
}

type githubJSONResponse struct {
	body    []byte
	headers http.Header
}

func (s *GitHubService) doGitHubJSONResponse(req *http.Request, target any) (http.Header, error) {
	if req == nil {
		return nil, fmt.Errorf("github API request is required")
	}
	health := s.personalRequestHealth(req)
	policy := s.retryPolicy
	policy.AllowReplay = !manualConnectionTest(req.Context()) && githubRequestReplayable(req)
	configuredOnRetry := policy.OnRetry
	policy.OnRetry = func(event httpretry.RetryEvent) {
		if configuredOnRetry != nil {
			configuredOnRetry(event)
		}
		var responseErr *httpretry.ResponseError
		if errors.As(event.Err, &responseErr) {
			applog.Infof("[github-service] received HTTP %d, retry attempt %d/%d in %v", responseErr.StatusCode, event.Attempt, event.MaxRetries, event.Delay)
		} else if event.Err != nil {
			applog.Infof("[github-service] network error, retry attempt %d/%d in %v: %v", event.Attempt, event.MaxRetries, event.Delay, event.Err)
		}
	}
	if req.Body != nil {
		defer req.Body.Close()
	}
	result, err := httpretry.DoStream(req.Context(), policy, func(attemptCtx context.Context) (githubJSONResponse, bool, error) {
		if err := checkTaskGitGrant(attemptCtx); err != nil {
			return githubJSONResponse{}, false, err
		}
		if err := s.checkBoundRequest(attemptCtx, req.URL); err != nil {
			return githubJSONResponse{}, false, err
		}
		attempt := req.Clone(attemptCtx)
		if req.Body != nil {
			if req.GetBody == nil {
				return githubJSONResponse{}, false, fmt.Errorf("github API request body cannot be replayed")
			}
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				return githubJSONResponse{}, false, bodyErr
			}
			attempt.Body = body
		}
		resp, requestErr := s.httpClient.Do(attempt)
		if requestErr != nil {
			if attemptCtx.Err() == nil {
				s.recordPersonalHealth(health, "Reconnecting")
			}
			if errors.Is(requestErr, errGitHubRedirectNotAllowed) {
				return githubJSONResponse{}, false, errGitHubRedirectNotAllowed
			}
			return githubJSONResponse{}, false, requestErr
		}
		defer resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusUnauthorized:
			s.recordPersonalHealth(health, "Authentication failed")
		case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout:
			s.recordPersonalHealth(health, "Reconnecting")
		}
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			if attemptCtx.Err() == nil && resp.StatusCode != http.StatusUnauthorized {
				s.recordPersonalHealth(health, "Reconnecting")
			}
			return githubJSONResponse{}, false, httpretry.NewStreamError(readErr)
		}
		result := githubJSONResponse{body: body, headers: resp.Header.Clone()}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			responseErr := fmt.Errorf("github API request failed (%d)", resp.StatusCode)
			if detail := formatGitHubAPIError(body); detail != "" {
				responseErr = fmt.Errorf("github API request failed (%d): %s", resp.StatusCode, detail)
			}
			return result, false, httpretry.NewResponseError(resp, responseErr)
		}
		return result, true, nil
	})
	if err != nil {
		return nil, err
	}
	if target != nil {
		if err := json.Unmarshal(result.body, target); err != nil {
			return nil, err
		}
	}
	s.recordPersonalHealth(health, "")
	return result.headers, nil
}

func githubRequestReplayable(req *http.Request) bool {
	if req == nil {
		return false
	}
	if strings.TrimSpace(req.Header.Get("Idempotency-Key")) != "" {
		return true
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

func formatGitHubAPIError(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}

	var payload struct {
		Message          string `json:"message"`
		DocumentationURL string `json:"documentation_url"`
		Errors           []struct {
			Message  string `json:"message"`
			Resource string `json:"resource"`
			Field    string `json:"field"`
			Code     string `json:"code"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &payload); err == nil {
		parts := make([]string, 0, 1+len(payload.Errors))
		if msg := strings.TrimSpace(payload.Message); msg != "" {
			parts = append(parts, msg)
		}
		for _, item := range payload.Errors {
			detail := strings.TrimSpace(item.Message)
			if detail == "" {
				bits := make([]string, 0, 3)
				if resource := strings.TrimSpace(item.Resource); resource != "" {
					bits = append(bits, resource)
				}
				if field := strings.TrimSpace(item.Field); field != "" {
					bits = append(bits, field)
				}
				if code := strings.TrimSpace(item.Code); code != "" {
					bits = append(bits, code)
				}
				detail = strings.TrimSpace(strings.Join(bits, " "))
			}
			if detail != "" {
				parts = append(parts, detail)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "; ")
		}
		if doc := strings.TrimSpace(payload.DocumentationURL); doc != "" {
			return doc
		}
	}

	if len(trimmed) > 300 {
		return trimmed[:300] + "..."
	}
	return trimmed
}

func (s *GitHubService) generateAppJWT(ctx context.Context) (string, error) {
	appCfg, err := s.getAppConfig(ctx)
	if err != nil {
		return "", err
	}
	if !appCfg.isConfigured() {
		return "", fmt.Errorf("github app is not configured")
	}

	privateKey, err := parseGitHubAppPrivateKey(appCfg.AppPrivateKey)
	if err != nil {
		return "", err
	}
	now := s.nowFn().UTC()
	claims := jwt.MapClaims{
		"iss": appCfg.AppID,
		"iat": now.Unix() - 60,
		"exp": now.Add(9 * time.Minute).Unix(),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := token.SignedString(privateKey)
	if err != nil {
		return "", err
	}
	return signed, nil
}

func parseGitHubAppPrivateKey(raw string) (*rsa.PrivateKey, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("github app private key is empty")
	}
	normalized := strings.ReplaceAll(raw, `\\n`, "\n")
	block, _ := pem.Decode([]byte(normalized))
	if block == nil {
		return nil, fmt.Errorf("invalid github app private key")
	}
	if pkcs1, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return pkcs1, nil
	}
	pkcs8, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing github app private key: %w", err)
	}
	priv, ok := pkcs8.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("github app private key must be RSA")
	}
	return priv, nil
}

func (s *GitHubService) isConfigured() bool {
	return strings.TrimSpace(s.appID) != "" && strings.TrimSpace(s.appSlug) != "" && strings.TrimSpace(s.appPrivateKey) != ""
}

func (cfg githubAppConfig) isConfigured() bool {
	return strings.TrimSpace(cfg.AppID) != "" && strings.TrimSpace(cfg.AppSlug) != "" && strings.TrimSpace(cfg.AppPrivateKey) != ""
}

func (s *GitHubService) getAppConfig(ctx context.Context) (githubAppConfig, error) {
	if n := selectedGitHub(ctx); n != nil {
		if n.Installation == "" {
			return githubAppConfig{ProjectRepoRoot: s.projectRepoRoot}, nil
		}
		return githubAppConfig{AppID: n.AppID, AppSlug: n.AppSlug, AppPrivateKey: n.Secret, ProjectRepoRoot: s.projectRepoRoot}, nil
	}
	cfg := githubAppConfig{
		AppID:           strings.TrimSpace(s.appID),
		AppSlug:         strings.TrimSpace(s.appSlug),
		AppPrivateKey:   strings.TrimSpace(s.appPrivateKey),
		ProjectRepoRoot: strings.TrimSpace(s.projectRepoRoot),
	}
	if s.settingsRepo == nil {
		return cfg, nil
	}

	if appID, err := s.settingsRepo.Get(ctx, GitHubSettingAppID); err == nil && strings.TrimSpace(appID) != "" {
		cfg.AppID = strings.TrimSpace(appID)
	} else if err != nil {
		return githubAppConfig{}, err
	}
	if appSlug, err := s.settingsRepo.Get(ctx, GitHubSettingAppSlug); err == nil && strings.TrimSpace(appSlug) != "" {
		cfg.AppSlug = strings.TrimSpace(appSlug)
	} else if err != nil {
		return githubAppConfig{}, err
	}
	if appPrivateKey, err := s.settingsRepo.Get(ctx, GitHubSettingAppPrivateKey); err == nil && strings.TrimSpace(appPrivateKey) != "" {
		cfg.AppPrivateKey = strings.TrimSpace(appPrivateKey)
	} else if err != nil {
		return githubAppConfig{}, err
	}
	if repoRoot, err := s.settingsRepo.Get(ctx, GitHubSettingProjectRepoRoot); err == nil && strings.TrimSpace(repoRoot) != "" {
		cfg.ProjectRepoRoot = strings.TrimSpace(repoRoot)
	} else if err != nil {
		return githubAppConfig{}, err
	}

	return cfg, nil
}

func NormalizeGitHubAuthMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case GitHubAuthModeApp:
		return GitHubAuthModeApp
	case GitHubAuthModePAT:
		return GitHubAuthModePAT
	default:
		return GitHubAuthModePAT
	}
}

func (s *GitHubService) resolveAuthMode(ctx context.Context, appCfg githubAppConfig) (string, error) {
	if n := selectedGitHub(ctx); n != nil {
		return n.fields().Mode, nil
	}
	if bound, ok := ctx.Value(githubBoundKey{}).(githubBound); ok {
		if bound.installation != "" {
			return GitHubAuthModeApp, nil
		}
		return GitHubAuthModePAT, nil
	}
	if s.personalConnections != nil {
		if s.settingsRepo != nil {
			mode, err := s.settingsRepo.Get(ctx, GitHubSettingAuthMode)
			if err != nil {
				return "", err
			}
			if mode == GitHubAuthModeApp || (strings.TrimSpace(mode) == "" && appCfg.isConfigured()) {
				return GitHubAuthModeApp, nil
			}
		}
		return GitHubAuthModePAT, nil
	}
	mode := ""
	if s.settingsRepo != nil {
		storedMode, err := s.settingsRepo.Get(ctx, GitHubSettingAuthMode)
		if err != nil {
			return "", err
		}
		mode = strings.ToLower(strings.TrimSpace(storedMode))
		if mode == GitHubAuthModePAT || mode == GitHubAuthModeApp {
			return mode, nil
		}

		pat, err := s.settingsRepo.Get(ctx, GitHubSettingPAT)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(pat) != "" {
			return GitHubAuthModePAT, nil
		}
	}
	if appCfg.isConfigured() {
		return GitHubAuthModeApp, nil
	}
	return GitHubAuthModePAT, nil
}

func (s *GitHubService) getPAT(ctx context.Context) (string, error) {
	if s.personalConnections != nil {
		c, err := s.PersonalConnection(ctx)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(c.PAT), nil
	}
	if s.settingsRepo == nil {
		return "", nil
	}
	pat, err := s.settingsRepo.Get(ctx, GitHubSettingPAT)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(pat), nil
}

// GlobalAPIEndpoint returns the GitHub API endpoint saved in the global settings.
// An empty string means public GitHub (https://api.github.com is the implicit default).
func (s *GitHubService) GlobalAPIEndpoint(ctx context.Context) string {
	if n := selectedGitHub(ctx); n != nil {
		return n.API
	}
	if s.personalConnections != nil {
		appCfg, configErr := s.getAppConfig(ctx)
		mode, modeErr := s.resolveAuthMode(ctx, appCfg)
		if configErr != nil || modeErr != nil {
			return ""
		}
		if mode != GitHubAuthModeApp {
			c, err := s.PersonalConnection(ctx)
			if err != nil {
				return ""
			}
			return c.APIEndpoint
		}
	}
	if s.settingsRepo == nil {
		return ""
	}
	v, _ := s.settingsRepo.Get(ctx, GitHubSettingAPIEndpoint)
	return strings.TrimSpace(v)
}
