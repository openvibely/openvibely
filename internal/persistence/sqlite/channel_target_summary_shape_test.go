package sqlite

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestChannelTargetSummaryQueryShape(t *testing.T) {
	db, counter := testutil.NewStatementCountingTestDB(t)
	repo := NewChannelTargetRepo(db)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	members := make([]channel.Member, 1200)
	for i := range members {
		members[i].ID = fmt.Sprintf("recipient%d@example.org", i)
	}
	rules, err := json.Marshal(map[string]any{"": map[string]channel.Rule{"actions.send": {Mode: "allow"}, "outbound.email": {Mode: "list", Members: members}}})
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id) VALUES('mail','email','organization','default','test','sender@example.org','sender','channel_mailboxes',1,'default');
 INSERT INTO channel_assignments(project_id,connection_id,provider,grant_revision) VALUES('default','mail','email',1)`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO channel_permissions(project_id,provider,revision,rules) VALUES('default','email',1,?)`, string(rules))
	require.NoError(t, err)
	counter.Reset()
	counter.SetEnabled(true)
	summary, err := repo.SummarizeByProject(ctx, "default")
	counter.SetEnabled(false)
	if err != nil {
		t.Fatal(err)
	}
	require.Equal(t, len(members), summary.Total)
	statements := strings.Join(counter.Statements(), "\n")
	if len(counter.Statements()) != 1 || !strings.Contains(statements, "GROUP BY platform, target_kind") {
		t.Fatalf("expected one grouped aggregate query: %s", statements)
	}
	if strings.Contains(statements, "channel_targets") {
		t.Fatalf("summary materialized targets: %s", statements)
	}
	if n := counter.SelectedTextBytes(); n > 2000 {
		t.Fatalf("summary read %d text bytes", n)
	}
}
