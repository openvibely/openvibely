package customauth

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestManagedWorkspaceTokenMetadata(t *testing.T) {
	cfg := Config{RefreshURL: "https://openvibely.ai/oauth/token", StandardTokenFields: true}
	token, err := DecodeTokenResponse(strings.NewReader(`{"access_token":"ovi_token","refresh_token":"refresh","expires_in":900,"account_id":"alice","account_email":"alice@example.com","workspace":{"id":"ws","url":"https://alice.openvibely.ai","status":"ready"}}`), cfg, "")
	require.NoError(t, err)
	require.True(t, token.WorkspacePresent)
	require.Equal(t, "alice@example.com", token.AccountEmail)
	require.Equal(t, "ws", token.Workspace.ID)
	require.True(t, ValidWorkspace(token.Workspace))
	token, err = DecodeTokenResponse(strings.NewReader(`{"access_token":"ovi_rotated","workspace":null}`), cfg, "refresh")
	require.NoError(t, err)
	require.True(t, token.WorkspacePresent)
	require.Nil(t, token.Workspace)
	require.Equal(t, "refresh", token.RefreshToken)
	// Other providers may use an unrelated workspace field; don't reinterpret it.
	token, err = DecodeTokenResponse(strings.NewReader(`{"access_token":"third-party","workspace":"some-id","account_email":"x@example.com"}`), Config{StandardTokenFields: true}, "")
	require.NoError(t, err)
	require.False(t, token.WorkspacePresent)
	require.Empty(t, token.AccountEmail)
}
