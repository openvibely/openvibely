package pages

import (
	"bytes"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestChannelConnectionHealthBadges(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram", "email", "x"} {
		t.Run(provider, func(t *testing.T) {
			for _, tc := range []struct {
				state   string
				retries int
				badge   string
			}{
				{"starting", 0, `badge-warning">Connecting`},
				{"starting", 1, `badge-warning">Reconnecting`},
				{"backoff", 1, `badge-warning">Reconnecting`},
				{"ready", 0, `badge-success">Connected`},
				{"authentication_failed", 0, `badge-error">Authentication failed`},
				{"disabled", 0, `badge-ghost">Disabled`},
			} {
				view := defaultChannelsSettingsView("project-1")
				var buf bytes.Buffer
				label := service.ConnectionHealthLabel(channel.Health{State: tc.state, Retries: tc.retries})
				if provider == "x" {
					view.HasXChannel = true
					view.XAccounts = []XAccountCard{{Selection: "channel:x:1:acct", Disabled: tc.state == "disabled", HealthLabel: label, Status: service.XConnectionStatus{Configured: true, Connected: tc.state == "ready", Username: "example"}}}
					require.NoError(t, SettingsContent(view).Render(t.Context(), &buf))
				} else {
					c := channel.Connection{Provider: provider, Enabled: tc.state != "disabled"}
					if channel.IsBot(provider) {
						c.DisplayName, c.BotUsername = "Support", "acme_support"
					}
					a := service.NativeAccount{Connection: c, Running: tc.state == "ready", Status: label}
					require.NoError(t, nativeCard(view, a).Render(t.Context(), &buf))
					if channel.IsBot(provider) {
						require.Contains(t, buf.String(), "Support (@acme_support)")
					}
				}
				require.Contains(t, buf.String(), tc.badge+"</span>")
			}
		})
	}
}
