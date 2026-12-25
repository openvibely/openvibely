package sqlite

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/pkg/filecontent"
	"github.com/stretchr/testify/require"
)

func generatedPoster(t *testing.T, db *sql.DB, task *models.Task) string {
	t.Helper()
	id := persistence.NewID()
	_, err := db.Exec(`INSERT INTO executions(id,task_id,status) VALUES(?,?,'completed')`, id, task.ID)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "video.mp4")
	require.NoError(t, NewAttachmentRepo(db).CreateGeneratedFile(defaultProjectFixtureContext(t.Context()), &models.GeneratedFile{ProjectID: task.ProjectID, ExecutionID: id, FilePath: path, FileName: "video.mp4", MediaType: "video/mp4"}))
	return saveTestPoster(t, path)
}

func saveTestPoster(t *testing.T, path string) string {
	t.Helper()
	dest := filecontent.VideoThumbnailPath(path)
	require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0700))
	require.NoError(t, os.WriteFile(dest, []byte("poster"), 0600))
	return dest
}

func TestPageDeletionThumbnailCleanupAfterCommit(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewPagePluginRepo(db)
	tasks := NewTaskRepo(db, nil)
	task := &models.Task{ProjectID: "default", Title: "Page", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	survivor := &models.Task{ProjectID: "default", Title: "Other", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, tasks.Create(ctx, task))
	require.NoError(t, tasks.Create(ctx, survivor))
	_, err := db.Exec(`INSERT INTO page_plugin_packages(id,plugin_id,version,name,content_hash,manifest_json,install_path) VALUES('pkg','clips','1','Clips','hash','{}','clips');
 INSERT INTO page_plugin_instances(id,project_id,package_id,page_id,title) VALUES('instance','default','pkg','clips','Clips');
 CREATE TRIGGER fail_page_delete BEFORE DELETE ON page_plugin_instances BEGIN SELECT RAISE(ABORT,'forced rollback'); END;`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO page_conversations(project_id,kind,instance_id,page_id,task_id) VALUES('default','plugin','instance','clips',?)`, task.ID)
	require.NoError(t, err)
	poster := generatedPoster(t, db, task)
	shared := filepath.Join(t.TempDir(), "shared.mp4")
	for _, id := range []string{task.ID, survivor.ID} {
		require.NoError(t, NewAttachmentRepo(db).Create(ctx, &models.Attachment{TaskID: id, FilePath: shared, FileName: "shared.mp4", MediaType: "video/mp4"}))
	}
	sharedPoster := saveTestPoster(t, shared)
	var canceled []string
	repo.SetThumbnailCanceler(func(ids ...string) {
		canceled = append(canceled, ids...)
		assertRowMissing(t, db, "tasks", task.ID)
		require.FileExists(t, poster)
	})
	require.ErrorContains(t, repo.DeleteInstance(ctx, "instance"), "forced rollback")
	require.Empty(t, canceled)
	require.FileExists(t, poster)
	assertRowPresent(t, db, "tasks", task.ID)
	_, err = db.Exec(`DROP TRIGGER fail_page_delete`)
	require.NoError(t, err)
	require.NoError(t, repo.DeleteInstance(ctx, "instance"))
	require.Equal(t, []string{task.ID}, canceled)
	require.NoFileExists(t, poster)
	require.FileExists(t, sharedPoster)
}

func TestThumbnailCleanupIndexedLookups(t *testing.T) {
	db := testutil.NewTestDB(t)
	capture := explainAttachmentCleanupQueryPlan(t, db, captureTaskPreviewPathsSQL, `["task"]`)
	references := explainAttachmentCleanupQueryPlan(t, db, unreferencedPreviewPathsSQL, `["clip.mp4"]`)
	for table, owner := range map[string]string{
		"task_attachments": "task_id",
		"chat_attachments": "execution_id",
		"generated_files":  "execution_id",
	} {
		require.Regexp(t, `SEARCH `+table+` USING .*INDEX .*\(`+owner+`=\?`, capture)
		require.Regexp(t, `SEARCH `+table+` USING .*INDEX .*\(file_path=\?`, references)
	}
}
