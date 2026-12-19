package cardcursor

import (
	"context"
	"fmt"
	"testing"
)

type benchmarkSkillCard struct {
	ID        string
	Name      string
	ProjectID string
	Scope     string
	Handle    string
}

func BenchmarkFinish(b *testing.B) {
	for _, count := range []int{200, 1000, 5000} {
		b.Run(fmt.Sprintf("rows=%d", count), func(b *testing.B) {
			rows := make([]benchmarkSkillCard, count)
			for i := range rows {
				rows[i] = benchmarkSkillCard{
					ID:        fmt.Sprintf("%032x", i+1),
					Name:      fmt.Sprintf("Skill %05d", (i*7919)%count),
					ProjectID: fmt.Sprintf("project-%04d", i%37),
					Scope:     "project",
					Handle:    fmt.Sprintf("skill-%05d", i),
				}
			}
			work := make([]benchmarkSkillCard, count)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				copy(work, rows)
				ctx := With(context.Background(), New("skills", "name_asc", "benchmark", ""))
				b.StartTimer()
				if _, _, err := Finish(ctx, work, 24); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
