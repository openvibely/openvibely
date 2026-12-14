package remote

import (
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestModelSelectionModesRemainUnqualified(t *testing.T) {
	const server = "0123456789abcdef"
	tag := tagger(server)
	require.Equal(t, "auto", tag("AgentID", "auto"))
	require.Equal(t, "default", tag("AgentID", "default"))
	const model = "0123456789abcdef0123456789abcdef"
	require.Equal(t, remoteid.ID(server, model), tag("AgentID", model))
	require.Equal(t, remoteid.ID(server, "default"), tag("ProjectID", "default"))
	for _, mode := range []string{"auto", "default", model} {
		result := struct{ AgentID string }{mode}
		TagIDs(server, &result)
		require.Equal(t, tag("AgentID", mode), result.AgentID)
	}
}
