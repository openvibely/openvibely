package service

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/internal/testutil/transferbench"
	"github.com/stretchr/testify/require"
)

// Exercise transfer itself, including repository resolution, independent task
// scopes and real HTTP. Neither endpoint retains a payload-sized buffer.
func BenchmarkComputerTransfer(b *testing.B) {
	for _, direction := range []string{"to_computer", "from_computer"} {
		for _, size := range []int64{1 << 20, 10 << 20, 25 << 20} {
			for _, concurrent := range []int{1, 4} {
				b.Run(fmt.Sprintf("%s/%dMiB/%d", direction, size>>20, concurrent), func(b *testing.B) {
					db := teststores.New(b)
					project := &models.Project{Name: "Transfer benchmark", RepoPath: b.TempDir()}
					require.NoError(b, db.Projects.Create(b.Context(), project))
					downloadPath := filepath.Join(project.RepoPath, "download-source")
					fixture, err := os.Create(downloadPath)
					require.NoError(b, err)
					_, err = io.CopyN(fixture, transferbench.Pattern{}, size)
					require.NoError(b, err)
					require.NoError(b, fixture.Close())
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method == http.MethodPut {
							n, err := io.Copy(io.Discard, r.Body)
							if err != nil || n != size {
								http.Error(w, "invalid upload", 400)
							}
							return
						}
						w.Header().Set("Content-Type", "application/octet-stream")
						f, err := os.Open(downloadPath)
						if err != nil {
							http.Error(w, err.Error(), 500)
							return
						}
						defer f.Close()
						_, _ = io.Copy(w, f)
					}))
					defer server.Close()
					svc := NewProjectComputerService(db.Projects, &fakeComputerProvisioner{connection: ComputerConnection{Endpoint: server.URL}})
					scopes := make([]*ProjectComputerService, concurrent)
					dirs := make([]string, concurrent)
					for i := range scopes {
						dirs[i] = b.TempDir()
						task := &models.Task{ProjectID: project.ID, Title: fmt.Sprintf("Transfer %d", i), Category: models.CategoryCompleted, Status: models.StatusCompleted, Priority: 1, WorktreePath: dirs[i]}
						require.NoError(b, db.Tasks.Create(b.Context(), task))
						var err error
						scopes[i], err = svc.ForTask(b.Context(), project.ID, task.ID)
						require.NoError(b, err)
						require.NoError(b, scopes[i].SetEnabled(b.Context(), project.ID, true))
						require.NoError(b, scopes[i].SetTaskEnabled(b.Context(), project.ID, true))
						if direction == "to_computer" {
							f, err := os.Create(filepath.Join(dirs[i], "payload"))
							require.NoError(b, err)
							_, err = io.CopyN(f, transferbench.Pattern{}, size)
							require.NoError(b, err)
							require.NoError(b, f.Close())
						}
					}
					b.SetBytes(size * int64(concurrent))
					b.ReportAllocs()
					stop := transferbench.Peak(b)
					b.ResetTimer()
					for n := 0; n < b.N; n++ {
						var wg sync.WaitGroup
						for i := range scopes {
							wg.Add(1)
							go func(i int) {
								defer wg.Done()
								_, err := scopes[i].transfer(b.Context(), project.ID, direction, "payload", "payload")
								if err != nil {
									b.Error(err)
								}
								if direction == "from_computer" {
									if err := os.Remove(filepath.Join(dirs[i], "payload")); err != nil {
										b.Error(err)
									}
								}
							}(i)
						}
						wg.Wait()
					}
					b.StopTimer()
					stop()
				})
			}
		}
	}
}
