package pages

import (
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/service"
)

func defaultChannelsSettingsView(projectID string) ChannelsSettingsView {
	return ChannelsSettingsView{
		CurrentProjectID:     projectID,
		SendResponses:        true,
		RichMessagesV2:       true,
		GitHubAuthMode:       service.GitHubAuthModePAT,
		SlackBotTokenMode:    service.SlackBotTokenSourceOAuth,
		SlackSendResponses:   true,
		DiscordSendResponses: true,
	}
}

func testMailbox() []service.NativeAccount {
	return []service.NativeAccount{{Connection: channel.Connection{ID: "mail", Provider: "email", DisplayName: "bot@example.com", Enabled: true}, Assignment: channel.Assignment{Active: true}}}
}
