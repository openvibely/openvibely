package handler

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/pkg/filecontent"
	"github.com/stretchr/testify/require"
)

// Opt-in measurements through the authorized attachment route, with real sips.
func TestAuthorizedHEICMeasurements(t *testing.T) {
	paths := os.Getenv("HEIC_PREVIEW_FIXTURES")
	if paths == "" {
		t.Skip("set HEIC_PREVIEW_FIXTURES")
	}
	tc := NewStoreTestContext(t)
	useTempUploadsDir(t)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	cpu := func() time.Duration {
		var total time.Duration
		for _, who := range []int{syscall.RUSAGE_SELF, syscall.RUSAGE_CHILDREN} {
			var r syscall.Rusage
			require.NoError(t, syscall.Getrusage(who, &r))
			total += time.Duration(r.Utime.Nano() + r.Stime.Nano())
		}
		return total
	}
	stats := func(v []time.Duration) (time.Duration, time.Duration) {
		sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
		return v[len(v)/2], v[(len(v)*95+99)/100-1]
	}
	original := nativePreviewCache
	t.Cleanup(func() { nativePreviewCache = original })
	for _, path := range strings.Split(paths, string(os.PathListSeparator)) {
		info, err := os.Stat(path)
		require.NoError(t, err)
		att := &models.Attachment{TaskID: task.ID, FileName: filepath.Base(path), FilePath: path, FileSize: info.Size()}
		require.NoError(t, tc.handler.attachmentRepo.Create(context.Background(), att))
		url := "/attachments/" + att.ID + "/download?project_id=" + project.ID + "&thumbnail=1"
		var baseline, warm []time.Duration
		var cold time.Duration
		before := cpu()
		for i := 0; i < 20; i++ {
			nativePreviewCache = filecontent.NewPreviewCache()
			start := time.Now()
			r := tc.HTTP().Get(url).Execute()
			require.Equal(t, 200, r.Code, r.Body.String())
			baseline = append(baseline, time.Since(start))
			require.EqualValues(t, 1, nativePreviewCache.ConversionStarts())
		}
		baselineCPU := cpu() - before
		nativePreviewCache = filecontent.NewPreviewCache()
		before = cpu()
		for i := 0; i < 20; i++ {
			start := time.Now()
			r := tc.HTTP().Get(url).Execute()
			require.Equal(t, 200, r.Code, r.Body.String())
			elapsed := time.Since(start)
			if i == 0 {
				cold = elapsed
			} else {
				warm = append(warm, elapsed)
			}
		}
		afterCPU := cpu() - before
		require.EqualValues(t, 1, nativePreviewCache.ConversionStarts(), "20 authorized requests must share one conversion")
		bm, bp := stats(baseline)
		wm, wp := stats(warm)
		t.Logf("%s bytes=%d baseline median=%s p95=%s cold=%s warm median=%s p95=%s CPU(self+children)=%s -> %s improvement=%.2f%%", filepath.Base(path), info.Size(), bm, bp, cold, wm, wp, baselineCPU, afterCPU, 100*(1-float64(wm)/float64(bm)))
	}
}
