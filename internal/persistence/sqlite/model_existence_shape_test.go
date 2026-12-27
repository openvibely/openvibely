package sqlite_test

import (
	"context"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite"
	"github.com/openvibely/openvibely/internal/testutil"
	"strings"
	"testing"
)

func TestModelExistenceProjectionShape(t *testing.T) {
	db, counter := testutil.NewStatementCountingTestDB(t)
	counter.Reset()
	counter.SetEnabled(true)
	_, err := sqlite.NewLLMConfigRepo(db).HasAny(persistence.WithServerMaintenance(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	statements := counter.Statements()
	if len(statements) != 1 {
		t.Fatalf("statements = %#v, want exactly one model availability query", statements)
	}
	stmt := strings.ToLower(strings.Join(strings.Fields(statements[0]), " "))
	if stmt != "select provider, model, auth_method, provider_connection_id, discovered_model_json from agent_configs where (discovery_visible=1 or is_default=1) and model!='pending-discovery'" {
		t.Fatalf("hasConfiguredModels query = %q, want only compatibility fields", statements[0])
	}

}
