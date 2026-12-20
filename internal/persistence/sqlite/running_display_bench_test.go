package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/transcript"
)

// Count logical transcript payload bytes crossing SQLite -> Go, not SQLite pages,
// index keys, hash states or filesystem I/O. Probe the same snapshot outside timing.
type runningReadProbe struct {
	sqlExecutor
	queries, payload, full, total int
}

func (p *runningReadProbe) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	p.queries++
	if strings.Contains(q, displayOutputSQL) {
		p.full++
		p.payload += p.total
	}
	return p.sqlExecutor.QueryRowContext(ctx, q, args...)
}
func (p *runningReadProbe) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	p.queries++
	// Initial open consumes the entire selected suffix. Count returned column bytes
	// using the same SELECT and bindings, without charging this probe to the read.
	if strings.Contains(q, " AS part\n FROM ") {
		var size int
		if err := p.sqlExecutor.QueryRowContext(ctx, `SELECT coalesce(sum(length(cast(part as blob))),0) FROM (`+q+`)`, args...).Scan(&size); err != nil {
			panic(err)
		}
		p.payload += size
	}
	return p.sqlExecutor.QueryContext(ctx, q, args...)
}

func runningBenchOutput(n int) string {
	var out strings.Builder
	body := strings.Repeat("0123456789abcdef", 75)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&out, "[Using tool: shell | echo %d]\n[Tool shell done]\n%s\n[/Tool]\n", i, body)
	}
	out.WriteString("[Using tool: shell | next]\n[Tool shell done]\npartial 🌍")
	return out.String()
}
func BenchmarkRunningDisplayRead(b *testing.B) {
	for _, n := range []int{100, 1000, 5000} {
		source := runningBenchOutput(n)
		for _, kind := range []string{"raw", "structured"} {
			b.Run(fmt.Sprintf("%s/%d", kind, n), func(b *testing.B) {
				t := newTranscriptBench(b)
				id := t.execution(b)
				if kind == "raw" {
					if err := t.repo.AppendOutput(t.ctx, id, source); err != nil {
						b.Fatal(err)
					}
				} else {
					records, err := transcript.DisplayRecords(transcript.ParseDisplay(source))
					if err != nil {
						b.Fatal(err)
					}
					for i := range records {
						records[i].MutationID = records[i].ItemID
					}
					if _, err = t.repo.AppendStructuredOutput(t.ctx, id, records); err != nil {
						b.Fatal(err)
					}
				}
				p := &runningReadProbe{sqlExecutor: t.repo.db, total: len(source)}
				tail, err := readDisplayTailRevision(t.ctx, p, id, 0, 1<<20, "")
				if err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				for b.Loop() {
					got, err := t.repo.GetDisplayExecutionTail(t.ctx, id)
					if err != nil || got.Output != tail.Text {
						b.Fatal("display mismatch", err)
					}
				}
				b.ReportMetric(float64(p.queries+1), "SQL/op") // one execution metadata SELECT
				b.ReportMetric(float64(p.payload), "read-B/op")
				b.ReportMetric(float64(len(tail.Text)), "returned-B/op")
				b.ReportMetric(float64(p.full), "full/op")
			})
		}
	}
}

// Measure the cost shifted to the writer separately from timed reads. Both
// versions receive the same single, coalesced write. Parsing fixtures is untimed.
func BenchmarkRunningDisplayWrite(b *testing.B) {
	source := runningBenchOutput(5000)
	records, err := transcript.DisplayRecords(transcript.ParseDisplay(source))
	if err != nil {
		b.Fatal(err)
	}
	for i := range records {
		records[i].MutationID = records[i].ItemID
	}
	for _, kind := range []string{"raw", "structured"} {
		b.Run(kind, func(b *testing.B) {
			t := newTranscriptBench(b)
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				id := t.execution(b)
				b.StartTimer()
				if kind == "raw" {
					if err := t.repo.AppendOutput(t.ctx, id, source); err != nil {
						b.Fatal(err)
					}
				} else if _, err := t.repo.AppendStructuredOutput(t.ctx, id, records); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// A separate benchmark flushes smaller chunks to exercise steady-state indexing.
func BenchmarkRunningDisplayFlush(b *testing.B) {
	t := newTranscriptBench(b)
	source := runningBenchOutput(1000)
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		id := t.execution(b)
		b.StartTimer()
		for rest := source; len(rest) > 0; {
			n := min(4096, len(rest))
			if err := t.repo.AppendOutput(t.ctx, id, rest[:n]); err != nil {
				b.Fatal(err)
			}
			rest = rest[n:]
		}
	}
}

// Exercise both indexed cursor types on the completed reader, including an
// older page whose upper bound falls inside a raw stream chunk.
func BenchmarkIndexedDisplayPages(b *testing.B) {
	source := runningBenchOutput(5000)
	for _, kind := range []string{"raw", "structured"} {
		b.Run(kind, func(b *testing.B) {
			t := newTranscriptBench(b)
			id := t.execution(b)
			var err error
			if kind == "raw" {
				err = t.repo.AppendOutput(t.ctx, id, source)
			} else {
				err = t.repo.FinalizeOutput(t.ctx, id, source)
			}
			if err != nil {
				b.Fatal(err)
			}
			var before int64
			for _, page := range []string{"initial", "older"} {
				const budget = 1 << 20
				want, err := t.repo.ReadProjectDisplayTail(t.ctx, "default", id, before, budget)
				if err != nil || want.Before == 0 || len(want.Text) == 0 {
					b.Fatal("missing page", err)
				}
				b.Run(page, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						got, err := t.repo.ReadProjectDisplayTail(t.ctx, "default", id, before, budget)
						if err != nil || got.Before != want.Before || got.Text != want.Text {
							b.Fatal("page mismatch", err)
						}
					}
					b.ReportMetric(float64(len(want.Text)), "returned-B/op")
				})
				before = want.Before
			}
		})
	}
}
