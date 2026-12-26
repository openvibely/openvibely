package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestCustomOAuthPermanentRefreshFailureRequiresReconnect(t *testing.T) {
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	for _, managed := range []bool{false, true} {
		name := "custom"
		if managed {
			name = "managed"
		}
		t.Run(name, func(t *testing.T) {
			env := teststores.New(t)
			repo := env.LLMConfigs
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			h := &Handler{llmConfigRepo: repo}
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"secret-token"}`))
			}))
			defer server.Close()
			cfg := models.LLMConfig{Name: "OAuth", Model: "test", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodOAuth, BaseURL: "https://example.com/v1", OAuthAccessToken: "old", OAuthRefreshToken: "revoked", CustomAuthConfigJSON: llmcustomauth.MarshalConfig(llmcustomauth.Config{RefreshURL: server.URL, AllowPrivateEndpoints: true})}
			if managed {
				cfg.PresetSlug = "openvibely"
				cfg.BaseURL = "https://openvibely.ai/inference/v1"
			}
			require.NoError(t, repo.Create(ctx, &cfg))
			err := h.refreshCustomCompatibleOAuth(ctx, &cfg, server.Client(), "old")
			require.ErrorIs(t, err, llmcustomauth.ErrReauthenticationRequired)
			require.NotContains(t, err.Error(), "secret-token")
			saved, err := repo.GetByID(ctx, cfg.ID)
			require.NoError(t, err)
			require.True(t, saved.OAuthNeedsReauth)
			require.ErrorIs(t, h.refreshCustomCompatibleOAuth(ctx, &cfg, server.Client(), "old"), llmcustomauth.ErrReauthenticationRequired)
			require.Equal(t, 1, calls, "subsequent checks must not retry revoked tokens")
			var updated bool
			if managed {
				updated, err = repo.ReplaceLinkedOAuthConnectionWithProfileIfRevision(ctx, cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider, "new", "new-refresh", 0, "account", "", "")
			} else {
				revision, advanced, advanceErr := repo.AdvanceCustomOAuthRevision(ctx, cfg.ID)
				require.NoError(t, advanceErr)
				require.True(t, advanced)
				updated, err = repo.UpdateCustomOAuthConnectionIfRevision(ctx, cfg.ID, revision, "new", "new-refresh", 0, "")
			}
			require.NoError(t, err)
			require.True(t, updated)
			saved, err = repo.GetByID(ctx, cfg.ID)
			require.NoError(t, err)
			require.False(t, saved.OAuthNeedsReauth)
			require.ErrorContains(t, llmcustomauth.PersistRefreshFailure(ctx, repo, cfg, llmcustomauth.ErrReauthenticationRequired), "configuration changed")
			saved, err = repo.GetByID(ctx, cfg.ID)
			require.NoError(t, err)
			require.False(t, saved.OAuthNeedsReauth, "late failure must not flag a new sign-in")
		})
	}
}
