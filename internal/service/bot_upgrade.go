package service

import (
	"context"
	"encoding/json"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type botImporter interface {
	ImportBot(context.Context, channel.Connection, []byte, string) (int, error)
}

// UpgradeBots runs before starting listeners. Identity discovery never starts
// a second gateway. Failed verifications leave the original settings intact.
func (r *ChannelMessageRouter) UpgradeBots(ctx context.Context, settings persistence.SettingsStore, telegramToken string) []string {
	var warnings []string
	if !r.ManagedBots() {
		return []string{"Bot installation storage unavailable"}
	}
	maintenance := persistence.WithServerMaintenance(ctx)
	all, err := r.connections.Desired(maintenance)
	if err != nil {
		return []string{"Bot inventory unavailable"}
	}
	existing := map[string]channel.Connection{}
	for _, c := range all {
		existing[c.ID] = c
		// Older disconnects left encrypted nonsecret settings just like a pause.
		if !c.Enabled && c.CredentialRef == "channel_bots" && r.native.vault != nil {
			var meta struct {
				Disconnected bool `json:"disconnected"`
			}
			if json.Unmarshal([]byte(c.Config), &meta) == nil && !meta.Disconnected {
				b, err := r.native.botConfig(maintenance, c)
				if err == nil && !botFields(c, b.values).HasToken {
					err = r.native.db.MarkBotDisconnected(maintenance, c)
				}
				if err != nil {
					warnings = append(warnings, c.Provider+" credential state unavailable")
				}
			}
		}
	}
	ctx = persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID)
	for _, provider := range []string{"slack", "discord", "telegram"} {
		id := "imported-" + provider
		if existing[id].ID != "" {
			continue
		}
		keys := []string{provider + "_bot_token", provider + "_bot_user_id", provider + "_send_responses"}
		switch provider {
		case "slack":
			keys = append(keys, SlackSettingTeamID, SlackSettingTeamName, SlackSettingClientID, SlackSettingClientSecret, SlackSettingAppToken, SlackSettingBotTokenSource, SlackSettingBotTokenOverride, SlackSettingConnectedAt, "slack_app_id")
		case "telegram":
			keys = append(keys, TelegramSettingRichMessagesV2, "telegram_offset")
		}
		v, err := settings.GetMany(ctx, keys)
		if err != nil {
			warnings = append(warnings, provider+" settings unavailable")
			continue
		}
		if provider == "telegram" && telegramToken != "" {
			v[TelegramSettingBotToken] = telegramToken
		}
		if v[provider+"_bot_token"] == "" && v[SlackSettingBotTokenOverride] == "" {
			if v[SlackSettingClientID] != "" {
				warnings = append(warnings, "slack OAuth setup incomplete")
			}
			continue
		}
		n := r.native
		c := channel.Connection{ID: id, Provider: provider, Enabled: true, OwnerKind: "organization", OwnerID: models.DefaultOrgID, CredentialRef: "channel_bots"}
		legacy := existing["legacy:"+provider]
		if legacy.Account != "" {
			c.Account, c.Scope = legacy.Account, legacy.Scope
		}
		v["connection_id"] = id
		verify, cancel := context.WithTimeout(ctx, 15*time.Second)
		bot, err := n.verifiedBot(verify, &c, &botSettings{values: v})
		cancel()
		if err != nil || n.vault == nil {
			warnings = append(warnings, provider+" upgrade pending identity or credential verification")
			continue
		}
		bot.StopInstallation()
		c.DisplayName = c.Account
		if v[SlackSettingTeamName] != "" {
			c.DisplayName = v[SlackSettingTeamName]
		}
		raw, err := json.Marshal(v)
		if err != nil {
			warnings = append(warnings, provider+" settings unavailable")
			continue
		}
		sealed := n.vault.Seal(nil, nil, raw, botLabel(c))
		unresolved, err := n.db.(botImporter).ImportBot(ctx, c, sealed, v["telegram_offset"])
		if err != nil {
			warnings = append(warnings, provider+" upgrade pending installation review")
		} else if unresolved > 0 {
			warnings = append(warnings, provider+" has unresolved legacy senders. Review assignments and Permissions.")
		}
	}
	return warnings
}
