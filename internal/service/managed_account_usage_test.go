package service

import (
	"context"
	"encoding/json"
	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"testing"
	"time"
)

func managedUsageFixture(t *testing.T, free bool) map[string]any {
	t.Helper()
	raw := `{"account_id":"account-a","plan":{"name":"Plus"},"balance":{"included_micro_usd":1234567,"purchased_micro_usd":5000000},"usage":{"daily":{"limit_micro_usd":100,"remaining_micro_usd":25,"resets_at":2000000000},"weekly":{"limit_micro_usd":200,"remaining_micro_usd":100},"monthly":{"limit_micro_usd":400,"remaining_micro_usd":300},"use_extra_credit":true},"billing_url":"https://openvibely.ai/billing/inference"}`
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatal(err)
	}
	if free {
		for _, key := range []string{"daily", "weekly", "monthly"} {
			data["usage"].(map[string]any)[key] = map[string]any{"limit_micro_usd": 0, "remaining_micro_usd": 0}
		}
	}
	return data
}
func TestManagedAccountUsageWindows(t *testing.T) {
	for _, free := range []bool{false, true} {
		result, err := ParseManagedAccountUsage(managedUsageFixture(t, free))
		if err != nil {
			t.Fatal(err)
		}
		if result.AccountID != "account-a" {
			t.Fatalf("account identity missing: %q", result.AccountID)
		}
		view := accountViewFromResult(*result)
		if len(view.Limits) != 3 || view.ManagedCredit == nil || view.ManagedCredit.Purchased != 5000000 || !view.ManagedCredit.UseExtraCredit {
			t.Fatalf("missing balance/windows: %+v", view)
		}
		want := []float64{75, 50, 25}
		if free {
			want = []float64{100, 100, 100}
		}
		for i, l := range view.Limits {
			if l.UsedPercent == nil || *l.UsedPercent != want[i] {
				t.Fatalf("window %d: %+v", i, l)
			}
		}
	}
	if _, err := ParseManagedAccountUsage(map[string]any{}); err == nil {
		t.Fatal("empty response masqueraded as zero usage")
	}
}
func TestManagedAccountUsageLiveAndGrouping(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		t.Run(map[bool]string{false: "desktop", true: "hosted"}[hosted], func(t *testing.T) {
			if hosted {
				t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "true")
				t.Setenv("OPENVIBELY_HOSTED_CONTROL_URL", "https://openvibely.ai")
				t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "fixture")
			} else {
				t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
			}
			env := teststores.New(t)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			for _, name := range []string{"one", "two"} {
				cfg := models.LLMConfig{Name: name, Model: "model", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", BaseURL: "https://openvibely.ai/inference/v1", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture", OAuthAccountID: "same-account", OAuthExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
				if hosted {
					cfg.AuthMethod = models.AuthMethodAPIKey
					cfg.OAuthAccessToken = ""
					cfg.OAuthAccountID = ""
				}
				if err := env.LLMConfigs.Create(ctx, &cfg); err != nil {
					t.Fatal(err)
				}
			}
			svc := NewUsageAnalyticsService(liveUsageWithoutStorage{}, env.LLMConfigs)
			calls := 0
			svc.SetManagedAccountUsageFetcher(func(context.Context, models.LLMConfig) (*models.AccountUsageResult, error) {
				calls++
				raw := managedUsageFixture(t, true)
				raw["account_email"] = "owner@example.com"
				return ParseManagedAccountUsage(raw)
			})
			accounts, err := svc.ListUsageAccounts(ctx)
			if err != nil || len(accounts) != 1 || accounts[0].Provider != "openvibely" {
				t.Fatalf("inventory: %+v %v", accounts, err)
			}
			view, err := svc.BuildLiveAnalyticsAccountLimits(ctx, persistence.UsageFilter{AccountGroupKey: accounts[0].Key})
			if err != nil || len(view.AccountLimits) != 1 || view.AccountLimits[0].Error != "" || view.AccountLimits[0].ManagedCredit == nil || calls != 1 {
				t.Fatalf("live: %+v calls=%d err=%v", view, calls, err)
			}
			if view.AccountLimits[0].AccountIdentity != "owner@example.com" {
				t.Fatalf("live identity = %q", view.AccountLimits[0].AccountIdentity)
			}
			resets, err := svc.usageResetRequest(ctx, accounts[0].Key, "", "")
			if err != nil || resets["available_count"] != 0 {
				t.Fatalf("resets: %v %v", resets, err)
			}
		})
	}
}

func TestSignedOutAccountsRemainInUsageInventory(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic, models.ProviderGemini, models.ProviderOpenAICompatible} {
		t.Run(string(provider), func(t *testing.T) {
			cfg := models.LLMConfig{ID: "model", Provider: provider, AuthMethod: models.AuthMethodOAuth, OAuthConnectionID: "account", OAuthNeedsReauth: true}
			if provider == models.ProviderOpenAICompatible {
				cfg.PresetSlug = "openvibely"
				cfg.BaseURL = managedinference.Origin + "/inference/v1"
			}
			if !accountUsageEligible(cfg) {
				t.Fatal("signed-out account disappeared from usage inventory")
			}
			groups := accountUsageGroups([]models.LLMConfig{cfg}, accountUsageProvider(cfg))
			if len(groups) != 1 || !accountUsageReauthStates([]models.LLMConfig{cfg})[usageAccountGroupKey(groups[0])] {
				t.Fatal("signed-out account must require reconnect")
			}
			cfg.OAuthNeedsReauth = false
			if accountUsageEligible(cfg) {
				t.Fatal("unconfigured account should not appear as connected")
			}
		})
	}
}

// account_email is supplied by the authenticated /inference/v1/balance endpoint.
// Legacy responses without it must not expose the internal account ID as a label.
func TestManagedAccountUsageIdentity(t *testing.T) {
	for _, email := range []string{"owner@example.com", ""} {
		raw := managedUsageFixture(t, false)
		if email != "" {
			raw["account_email"] = "  " + email + "  "
		}
		result, err := ParseManagedAccountUsage(raw)
		if err != nil {
			t.Fatal(err)
		}
		if result.AccountDisplayName != email {
			t.Fatalf("display identity = %q, want %q", result.AccountDisplayName, email)
		}
		view := accountViewFromResult(*result)
		if view.AccountIdentity != email {
			t.Fatalf("badge identity = %q, want %q", view.AccountIdentity, email)
		}
	}
}
