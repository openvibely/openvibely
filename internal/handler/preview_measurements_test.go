package handler

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/pkg/filecontent"
	"github.com/stretchr/testify/require"
)

// Opt in on macOS or Windows with a supported native decoder. All workloads use
// actual attachment routes and the same signed viewer session; no decoder mock.
func TestAuthorizedHEICMeasurements(t *testing.T) {
	paths := os.Getenv("HEIC_PREVIEW_FIXTURES")
	if paths == "" {
		t.Skip("set HEIC_PREVIEW_FIXTURES to an OS path-list of ~1/5/15 MiB valid HEIC/HEIF fixtures")
	}
	require.True(t, runtime.GOOS == "darwin" || runtime.GOOS == "windows", "native measurement requires macOS or Windows")
	t.Logf("host os=%s arch=%s logical_cpus=%d go=%s; record OS version, hardware, decoder and source dimensions alongside these results", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.Version())
	tc, e := organizationTestApp(t, true)
	tc.handler.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	ctx := t.Context()
	org := tc.handler.organizationSvc
	token, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	member, err := org.Accept(ctx, token, "preview-measurement", "preview-measurement-password", "")
	require.NoError(t, err)
	login := orgRequest(e, http.MethodPost, "/login", url.Values{"username": {"preview-measurement"}, "password": {"preview-measurement-password"}}, nil)
	require.Equal(t, 302, login.Code)
	cookie := orgCookie(t, login)
	project := tc.CreateProject().Build()
	task := tc.CreateTask(project.ID).Build()
	policy, err := tc.stores.ProjectAccess.Get(ctx, project.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, tc.stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, member.UserID, "viewer"))
	original := nativePreviewCache
	t.Cleanup(func() { nativePreviewCache = original })
	cpu := func() time.Duration { v, err := previewMeasurementSelfCPU(); require.NoError(t, err); return v }
	type fixture struct {
		url  string
		size uint64
		hash [32]byte
	}
	register := func(path string) fixture {
		ext := strings.ToLower(filepath.Ext(path))
		require.True(t, ext == ".heic" || ext == ".heif", "fixture must have a HEIC/HEIF extension")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NotEmpty(t, data)
		require.LessOrEqual(t, len(data), 20<<20)
		hash := sha256.Sum256(data)
		t.Logf("fixture name=%s bytes=%d sha256=%x", filepath.Base(path), len(data), hash)
		att := &models.Attachment{TaskID: task.ID, FileName: filepath.Base(path), FilePath: path, FileSize: int64(len(data))}
		require.NoError(t, tc.handler.attachmentRepo.Create(ctx, att))
		return fixture{url: "/attachments/" + att.ID + "/download?project_id=" + project.ID + "&thumbnail=1", size: uint64(len(data)), hash: hash}
	}
	type response struct {
		latency time.Duration
		status  int
		body    string
	}
	request := func(url string) response {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		start := time.Now()
		e.ServeHTTP(rec, req)
		result := response{latency: time.Since(start), status: rec.Code}
		if rec.Code != 200 {
			result.body = rec.Body.String()
		}
		return result
	}
	verify := func(r response) { require.Equal(t, 200, r.status, r.body) }
	stats := func(v []time.Duration) (time.Duration, time.Duration) {
		copyV := append([]time.Duration(nil), v...)
		sort.Slice(copyV, func(i, j int) bool { return copyV[i] < copyV[j] })
		median := copyV[len(copyV)/2]
		if len(copyV)%2 == 0 {
			median = (copyV[len(copyV)/2-1] + median) / 2
		}
		return median, copyV[(len(copyV)*95+99)/100-1]
	}
	logMetrics := func(label string, s filecontent.PreviewCacheStats, self time.Duration) {
		data, err := json.Marshal(s)
		require.NoError(t, err)
		t.Logf("%s metrics=%s server_cpu=%s decoder_cpu=%s combined_cpu=%s (durations in JSON are nanoseconds)", label, data, self, s.ConverterCPU, self+s.ConverterCPU)
	}
	assertWork := func(s filecontent.PreviewCacheStats, n, bytes uint64) {
		require.Equal(t, n, s.ConversionStarts)
		require.Equal(t, n, s.ProcessStarts)
		require.Equal(t, n, s.SourceWrites)
		require.Equal(t, bytes, s.SourceBytes)
		require.LessOrEqual(t, s.PeakConversions, 2)
		require.LessOrEqual(t, s.PeakRetainedBytes, 32<<20)
		require.LessOrEqual(t, s.RetainedEntries, 64)
	}
	for _, path := range strings.Split(paths, string(os.PathListSeparator)) {
		f := register(path)
		var cold, warm []time.Duration
		var baseline filecontent.PreviewCacheStats
		before := cpu()
		for i := 0; i < 20; i++ {
			nativePreviewCache = filecontent.NewPreviewCache()
			r := request(f.url)
			verify(r)
			cold = append(cold, r.latency)
			s := nativePreviewCache.Stats()
			assertWork(s, 1, f.size)
			baseline.ConversionStarts += s.ConversionStarts
			baseline.ProcessStarts += s.ProcessStarts
			baseline.SourceWrites += s.SourceWrites
			baseline.SourceBytes += s.SourceBytes
			baseline.ConverterCPU += s.ConverterCPU
		}
		baselineCPU := cpu() - before
		nativePreviewCache = filecontent.NewPreviewCache()
		before = cpu()
		var first time.Duration
		for i := 0; i < 20; i++ {
			r := request(f.url)
			verify(r)
			if i == 0 {
				first = r.latency
			} else {
				warm = append(warm, r.latency)
			}
		}
		cachedCPU := cpu() - before
		s := nativePreviewCache.Stats()
		assertWork(s, 1, f.size)
		cm, cp := stats(cold)
		wm, wp := stats(warm)
		improvement := 100 * (1 - float64(wm)/float64(cm))
		t.Logf("%s cold median=%s p95=%s cached-first=%s warm median=%s p95=%s improvement=%.2f%%", filepath.Base(path), cm, cp, first, wm, wp, improvement)
		t.Logf("baseline-20 conversions=%d process_starts=%d source_writes=%d source_bytes=%d server_cpu=%s decoder_cpu=%s combined_cpu=%s", baseline.ConversionStarts, baseline.ProcessStarts, baseline.SourceWrites, baseline.SourceBytes, baselineCPU, baseline.ConverterCPU, baselineCPU+baseline.ConverterCPU)
		logMetrics("cached-20", s, cachedCPU)
		if f.size >= 4<<20 && improvement < 50 {
			t.Errorf("%s: warm median target unmet (%.2f%%); investigate host/decoder/source-read costs", path, improvement)
		}
	}
	// Set ten real distinct files for representative concurrency results. Otherwise
	// generate explicitly labelled byte-distinct containers from the first fixture.
	distinct := strings.Split(os.Getenv("HEIC_PREVIEW_DISTINCT_FIXTURES"), string(os.PathListSeparator))
	if len(distinct) == 1 && distinct[0] == "" {
		source, err := os.ReadFile(strings.Split(paths, string(os.PathListSeparator))[0])
		require.NoError(t, err)
		t.Log("distinct concurrency uses synthetic trailing-byte variants; provide HEIC_PREVIEW_DISTINCT_FIXTURES for representative images")
		dir := t.TempDir()
		distinct = nil
		for i := 0; i < 10; i++ {
			path := filepath.Join(dir, fmt.Sprintf("distinct-%d.heic", i))
			require.NoError(t, os.WriteFile(path, append(append([]byte(nil), source...), byte(i)), 0600))
			distinct = append(distinct, path)
		}
	}
	require.Len(t, distinct, 10, "HEIC_PREVIEW_DISTINCT_FIXTURES must contain ten different source files")
	var fs []fixture
	seen := map[[32]byte]bool{}
	for _, path := range distinct {
		f := register(path)
		require.False(t, seen[f.hash], "distinct workload contains identical source bytes")
		seen[f.hash] = true
		fs = append(fs, f)
	}
	for _, same := range []bool{true, false} {
		nativePreviewCache = filecontent.NewPreviewCache()
		startGate := make(chan struct{})
		results := make([]response, 10)
		var wg sync.WaitGroup
		var sourceBytes, maxSource uint64
		for i := 0; i < 10; i++ {
			f := fs[i]
			if same {
				f = fs[0]
			}
			sourceBytes += f.size
			maxSource = max(maxSource, f.size)
			wg.Add(1)
			go func(i int, f fixture) { defer wg.Done(); <-startGate; results[i] = request(f.url) }(i, f)
		}
		before := cpu()
		start := time.Now()
		close(startGate)
		wg.Wait()
		elapsed := time.Since(start)
		self := cpu() - before
		var latencies []time.Duration
		for _, r := range results {
			verify(r)
			latencies = append(latencies, r.latency)
		}
		s := nativePreviewCache.Stats()
		count := uint64(10)
		if same {
			count = 1
			sourceBytes = fs[0].size
		}
		assertWork(s, count, sourceBytes)
		median, p95 := stats(latencies)
		label := fmt.Sprintf("concurrent-10 same=%t", same)
		t.Logf("%s median=%s p95=%s all-complete=%s peak-temporary-source-bytes-upper-bound=%d", label, median, p95, elapsed, uint64(s.PeakConversions)*maxSource)
		logMetrics(label, s, self)
	}
}
