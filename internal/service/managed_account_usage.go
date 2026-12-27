package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
)

var accountUsageProviders = []string{"openai", "anthropic", "gemini", "openvibely"}

// The hosted workspace credential belongs to the installation's original
// organization. A matching preset in another organization cannot borrow it.
func (s *UsageAnalyticsService) accountUsageConfigs(ctx context.Context) ([]models.LLMConfig, error) {
	configs, err := s.llmConfigRepo.List(ctx)
	if err != nil {
		return nil, err
	}
	if usageOrganization(ctx) != models.DefaultOrgID {
		configs = slices.DeleteFunc(configs, func(cfg models.LLMConfig) bool {
			return managedUsageConfig(cfg) && cfg.AuthMethod == models.AuthMethodAPIKey
		})
	}
	return configs, nil
}

func managedUsageConfig(c models.LLMConfig) bool {
	return c.Provider == models.ProviderOpenAICompatible && c.PresetSlug == "openvibely"
}
func accountUsageProvider(c models.LLMConfig) string {
	if managedUsageConfig(c) {
		return "openvibely"
	}
	return string(c.Provider)
}
func accountUsageEligible(c models.LLMConfig) bool {
	if managedUsageConfig(c) {
		if c.IsManagedGuest() {
			return true
		}
		origin, token := managedinference.WorkspaceCredential()
		if token != "" {
			return c.AuthMethod == models.AuthMethodAPIKey && c.BaseURL == origin+"/inference/v1"
		}
		return c.AuthMethod == models.AuthMethodOAuth && c.BaseURL == managedinference.Origin+"/inference/v1" && (strings.TrimSpace(c.OAuthAccessToken) != "" || (c.OAuthNeedsReauth && c.OAuthConnectionID != ""))
	}
	return (c.Provider == models.ProviderOpenAI || c.Provider == models.ProviderAnthropic || c.Provider == models.ProviderGemini) && c.AuthMethod == models.AuthMethodOAuth && (strings.TrimSpace(c.OAuthAccessToken) != "" || (c.OAuthNeedsReauth && c.OAuthConnectionID != ""))
}
func (s *UsageAnalyticsService) SetManagedAccountUsageFetcher(f func(context.Context, models.LLMConfig) (*models.AccountUsageResult, error)) {
	s.managedAccountFetcher = f
}

// ParseManagedAccountUsage normalizes Hosted into the same account windows as other providers.
func ParseManagedAccountUsage(raw map[string]any) (*models.AccountUsageResult, error) {
	type window struct {
		Limit     int64 `json:"limit_micro_usd"`
		Remaining int64 `json:"remaining_micro_usd"`
		Reset     int64 `json:"resets_at"`
	}
	var data struct {
		AccountID    string `json:"account_id"`
		AccountEmail string `json:"account_email"`
		Plan         *struct {
			Name string `json:"name"`
			ID   string `json:"id"`
		} `json:"plan"`
		Balance *struct {
			Included  int64 `json:"included_micro_usd"`
			Purchased int64 `json:"purchased_micro_usd"`
		} `json:"balance"`
		Usage *struct {
			Daily   *window `json:"daily"`
			Weekly  *window `json:"weekly"`
			Monthly *window `json:"monthly"`
			Extra   bool    `json:"use_extra_credit"`
		} `json:"usage"`
		BillingURL string `json:"billing_url"`
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(b, &data); err != nil {
		return nil, err
	}
	if data.Plan == nil || data.Balance == nil || data.Usage == nil || data.Usage.Daily == nil || data.Usage.Weekly == nil || data.Usage.Monthly == nil {
		return nil, fmt.Errorf("invalid managed usage response")
	}
	result := &models.AccountUsageResult{Provider: "openvibely", AccountID: data.AccountID, AccountDisplayName: strings.TrimSpace(data.AccountEmail), PlanType: data.Plan.Name, ManagedCredit: &models.ManagedAccountCredit{Included: data.Balance.Included, Purchased: data.Balance.Purchased, UseExtraCredit: data.Usage.Extra, BillingURL: data.BillingURL}, FetchedAt: time.Now()}
	if result.PlanType == "" {
		result.PlanType = data.Plan.ID
	}
	for _, v := range []struct {
		key, label string
		minutes    int
		w          *window
	}{{"daily", "Daily limit", 1440, data.Usage.Daily}, {"weekly", "Weekly limit", 10080, data.Usage.Weekly}, {"monthly", "Monthly limit", 0, data.Usage.Monthly}} {
		used := float64(100) // No quota means zero remaining, not a full meter.
		if v.w.Limit > 0 {
			remaining := v.w.Remaining
			if remaining < 0 {
				remaining = 0
			}
			if remaining > v.w.Limit {
				remaining = v.w.Limit
			}
			used = 100 - 100*float64(remaining)/float64(v.w.Limit)
		}
		l := models.AccountUsageExtraLimit{LimitKey: v.key, Label: v.label, UsedPercent: &used}
		if v.minutes > 0 {
			m := v.minutes
			l.WindowMinutes = &m
		}
		if v.w.Reset > 0 {
			r := time.Unix(v.w.Reset, 0).UTC().Format(time.RFC3339)
			l.ResetAt = &r
		}
		result.ExtraLimits = append(result.ExtraLimits, l)
	}
	return result, nil
}
