package pages

import (
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
)

// ChannelsSettingsView contains all channel state rendered by the Channels settings page and fragment.
type ChannelsSettingsView struct {
	TelegramToken          string
	IsBotRunning           bool
	AuthorizedUsers        []models.TelegramAuthorizedUser
	SlackAuthorizedUsers   []models.SlackAuthorizedUser
	DiscordAuthorizedUsers []models.DiscordAuthorizedUser
	XAuthorizedUsers       []models.XAuthorizedUser
	XStatus                service.XConnectionStatus
	XAccounts              []XAccountCard
	XHasConsumerKey        bool
	XHasConsumerSecret     bool
	XHasAccessToken        bool
	XHasAccessTokenSecret  bool
	XSendResponses         bool
	CurrentProjectID       string
	CurrentProjectName     string
	// WebhookBaseURL overrides the browser origin for remote projects and native windows.
	WebhookBaseURL               string
	WebhookServerURLs            map[string]string
	SendResponses                bool
	RichMessagesV2               bool
	GitHubStatus                 service.GitHubConnectionStatus
	GitHubAuthMode               string
	GitHubAppID                  string
	GitHubAppSlug                string
	GitHubPrivateKeyValue        string
	GitHubPATValue               string
	GitHubPersonal               bool
	GitHubRevision               string
	GitHubAuthorName             string
	GitHubAuthorEmail            string
	GitHubAPIEndpoint            string
	GitHubHasPrivateKey          bool
	GitHubHasPAT                 bool
	SlackStatus                  service.SlackConnectionStatus
	SlackClientID                string
	SlackClientSecret            string
	SlackAppToken                string
	SlackBotToken                string
	SlackBotTokenMode            string
	SlackHasClientID             bool
	SlackHasClientSecret         bool
	SlackHasAppToken             bool
	SlackHasBotToken             bool
	SlackSendResponses           bool
	DiscordStatus                service.DiscordConnectionStatus
	DiscordBotToken              string
	DiscordSendResponses         bool
	EmailStatus                  service.EmailConnectionStatus
	EmailAuthorizedSenders       []models.EmailAuthorizedSender
	EmailPasswordValue           string
	EmailSendResponses           bool
	EmailSkipAttachments         bool
	EmailMarkExistingSeenOnStart bool
	EmailPollIntervalSeconds     string
	HasTelegramChannel           bool
	HasGitHubChannel             bool
	HasSlackChannel              bool
	HasDiscordChannel            bool
	HasXChannel                  bool
	HasEmailChannel              bool
	Webhooks                     []models.WebhookEndpoint
	WebhooksPageOffset           int
	WebhooksSearch               string
	ChannelTypeFilter            string
	ConnectionStateFilter        string
	WebhookEnabledFilter         string
	Sort                         string
	WebhooksHasMore              bool
	ChannelTargets               []models.ChannelTarget
	SendMessageExplicitTargets   bool
}

func (v ChannelsSettingsView) webhookProjectBase(projectID string) string {
	if projectID == v.CurrentProjectID {
		return v.WebhookBaseURL
	}
	server, _ := remoteid.ServerOf(projectID)
	return v.WebhookServerURLs[server]
}

func (v ChannelsSettingsView) webhookURLUnavailable(projectID string) bool {
	_, remote := remoteid.ServerOf(projectID)
	return remote && v.webhookProjectBase(projectID) == ""
}
