package openai_compatible

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestDiscoveredCustomOAuthModelsUseReconnectedOwner(t *testing.T) {
	var authorization []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = append(authorization, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	env := teststores.New(t)
	repo := env.Stores.LLMConfigs
	seed := &models.LLMConfig{Name: "Custom OAuth", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodOAuth, Model: "original", Transport: "chat_completions", BaseURL: srv.URL + "/v1", OAuthAccessToken: "old", CustomAuthConfigJSON: llmcustomauth.MarshalConfig(llmcustomauth.Config{AllowPrivateEndpoints: true, AuthorizationMode: "bearer"})}
	p, err := repo.CreateProviderConnection(ctx, seed, "Custom")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "one", Visible: true}, {ID: "two", Visible: true}}, "live"))
	revision, ok, err := repo.AdvanceCustomOAuthRevision(ctx, seed.ID)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = repo.UpdateCustomOAuthConnectionIfRevision(ctx, seed.ID, revision, "reconnected", "refresh", 0, "")
	require.NoError(t, err)
	require.True(t, ok)
	options, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	adapter := NewWithConfigRepo(repo, nil, nil)
	for _, option := range options {
		if option.ID == seed.ID || option.ProviderConnectionID != p.ID {
			continue
		}
		cfg, err := repo.GetByID(ctx, option.ID)
		require.NoError(t, err)
		_, err = adapter.Call(ctx, llmcontracts.AgentRequest{Operation: llmcontracts.OperationDirect, Message: "hello", Agent: *cfg}, ".")
		require.NoError(t, err)
	}
	require.Equal(t, []string{"Bearer reconnected", "Bearer reconnected"}, authorization)
}
