package handler

import (
	"bytes"
	"image"
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestTaskImageTilesRequireOwnershipAndPreserveOriginal(t *testing.T) {
	tc := NewStoreTestContext(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	path := filepath.Join(t.TempDir(), "review.png")
	data, err := os.ReadFile("../../docs/avatar.png")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0600))
	file := &models.Attachment{TaskID: task.ID, FileName: "review.png", FilePath: path, MediaType: "image/png", FileSize: int64(len(data))}
	require.NoError(t, tc.handler.attachmentRepo.Create(targetOwnerContext(t), file))
	base := "/attachments/" + file.ID + "/download?project_id="
	url := base + project.ID
	grid := tc.HTTP().Get("/tasks/" + task.ID + "/attachments?project_id=" + project.ID).Execute()
	require.Contains(t, grid.Body.String(), url+"&amp;thumbnail=1&amp;tile=1")
	require.Contains(t, grid.Body.String(), `href="`+url+`"`)
	for range 2 {
		response := tc.HTTP().Get(url + "&thumbnail=1&tile=1").Execute()
		require.Equal(t, 200, response.Code)
		require.Equal(t, "private, no-store", response.Header().Get("Cache-Control"))
		cfg, _, err := image.DecodeConfig(bytes.NewReader(response.Body.Bytes()))
		require.NoError(t, err)
		require.Equal(t, 240, cfg.Width)
		require.Equal(t, 240, cfg.Height)
		require.Less(t, response.Body.Len(), len(data))
	}
	for _, extra := range []string{"", "&thumbnail=1", "&thumbnail=1&tile=1&download=1", "&thumbnail=1&tile=1&raw=1"} {
		got := tc.HTTP().Get(url + extra).Execute()
		require.Equal(t, 200, got.Code)
		require.True(t, bytes.Equal(data, got.Body.Bytes()), "changed source in %q", extra)
	}
	other := tc.CreateProject().Build()
	require.Equal(t, 404, tc.HTTP().Get(base+other.ID+"&thumbnail=1&tile=1").Execute().Code)
	require.NoError(t, os.Remove(path))
	require.Equal(t, 404, tc.HTTP().Get(url+"&thumbnail=1&tile=1").Execute().Code)
}
