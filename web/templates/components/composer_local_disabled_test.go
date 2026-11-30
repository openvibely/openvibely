package components

import (
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/stretchr/testify/require"
)

func TestComposerDisabledLocalPreservesRemoteDestination(t *testing.T) {
	remote := remoteid.ID("1234567890abcdef", "remote-project")
	ctx := templateui.WithLocalComposerEnabled(context.Background(), false)
	var out strings.Builder
	require.NoError(t, ChatInputForm(ChatInputFormConfig{FormID: "test", InputID: "message", ProjectInputID: "destination", DestinationScope: models.AllProjectsID, ProjectChoices: []models.Project{{ID: "local-project", Name: "Local"}, {ID: remote, Name: "Remote"}}}).Render(ctx, &out))
	require.NotContains(t, out.String(), `<li data-value="local-project"`)
	require.Contains(t, out.String(), `<li data-value="`+remote+`" data-remote="true"`)
	require.Contains(t, out.String(), `data-local-enabled="false"`)
}
