package customauth

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func ValidWorkspace(w *Workspace) bool {
	if w == nil {
		return true
	}
	u, err := url.Parse(w.URL)
	return err == nil && w.ID != "" && u.Scheme == "https" && u.User == nil && u.Port() == "" && strings.HasSuffix(u.Hostname(), ".openvibely.ai") && (u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.Fragment == ""
}

// Workspace metadata is trusted only from OV's fixed token endpoint. The write
// is conditional on the newly saved token so a late response cannot replace
// metadata belonging to a newer sign-in or refresh.
func PersistWorkspace(ctx context.Context, repo any, cfg models.LLMConfig, tokens TokenSet) error {
	if cfg.PresetSlug != "openvibely" || cfg.OAuthTokenURL != "https://openvibely.ai/oauth/token" || !tokens.WorkspacePresent {
		return nil
	}
	if !ValidWorkspace(tokens.Workspace) {
		return fmt.Errorf("invalid hosted workspace destination")
	}
	state, err := ParseState(cfg.CustomAuthStateJSON)
	if err != nil {
		return err
	}
	state.Workspace = tokens.Workspace
	if local, ok := repo.(interface {
		Local() persistence.LLMConfigStore
	}); ok {
		repo = local.Local()
	}
	writer, ok := repo.(interface {
		SaveManagedWorkspace(context.Context, string, string, string, string) error
	})
	if !ok {
		return fmt.Errorf("workspace metadata storage unavailable")
	}
	return writer.SaveManagedWorkspace(ctx, cfg.ID, cfg.OAuthConnectionID, tokens.AccessToken, MarshalState(state))
}
