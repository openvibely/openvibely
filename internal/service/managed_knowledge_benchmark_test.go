package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/pkg/knowledgecache"
)

// BenchmarkKnowledgeConsumers exercises the real cached skills and memory
// consumers, including project/agent repository reads and Markdown rendering.
// One operation is a group of project starts, not one indexed entry.
func BenchmarkKnowledgeConsumers(b *testing.B) {
	for _, size := range []int{100, 1000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			ctx := context.Background()
			stores := teststores.New(b).Stores
			worker := NewWorkerService(nil, 0, stores.Projects)
			worker.SetLifecycleAgentRepo(stores.Agents)
			tasks := make([]models.Task, 9)
			agentTasks := make([]models.Task, 9)
			roots := make([]string, 9)
			write := func(path, body string) {
				b.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					b.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					b.Fatal(err)
				}
			}
			for i := range tasks {
				repo := b.TempDir()
				roots[i] = filepath.Join(repo, ".openvibely")
				project := &models.Project{Name: fmt.Sprint("bench", i), RepoPath: repo}
				if err := stores.Projects.Create(ctx, project); err != nil {
					b.Fatal(err)
				}
				agent := &models.Agent{Key: fmt.Sprintf("benchmark-agent-%d", i), Name: "Benchmark", Enabled: true, ProjectID: project.ID}
				if err := stores.Agents.Create(ctx, agent); err != nil {
					b.Fatal(err)
				}
				tasks[i] = models.Task{ID: fmt.Sprint("turn", i), ProjectID: project.ID}
				agentTasks[i] = tasks[i]
				agentTasks[i].AgentDefinitionID = &agent.ID
				var skills, owned, memories strings.Builder
				for j := 0; j < size; j++ {
					key := fmt.Sprintf("skill-%04d", j)
					fmt.Fprintf(&skills, "## %s\n", key)
					fmt.Fprintf(&owned, "## %s/%s\n", agent.Key, key)
					fmt.Fprintf(&memories, "- fact-%04d.md: durable project fact\n", j)
					write(filepath.Join(roots[i], "skills", key, "SKILL.md"), "Useful instructions\n")
					write(filepath.Join(roots[i], "agents", agent.Key, "skills", key, "SKILL.md"), "Owned instructions\n")
					write(filepath.Join(roots[i], "memories", fmt.Sprintf("fact-%04d.md", j)), "Durable fact\n")
				}
				write(filepath.Join(roots[i], "skills", "SKILLS.md"), skills.String())
				write(filepath.Join(roots[i], "agents", agent.Key, "SKILLS.md"), owned.String())
				write(filepath.Join(roots[i], "memories", "MEMORIES.md"), memories.String())
			}
			defer knowledgecache.CloseShared()
			for _, owned := range []bool{false, true} {
				b.Run(fmt.Sprintf("agent=%t", owned), func(b *testing.B) {
					selected := tasks
					if owned {
						selected = agentTasks
					}
					load := func(i int) {
						skill := worker.cachedKnowledgeSkills(ctx, selected[i])
						mem := worker.cachedKnowledgeMemories(ctx, selected[i])
						if skill.catalog == nil || skill.index == "" || mem == "" {
							b.Error("empty consumer output")
						}
					}
					for _, starts := range []int{1, 4, 8} {
						b.Run(fmt.Sprint(starts), func(b *testing.B) {
							for _, phase := range []string{"cold", "rebuild", "warm", "unrelated"} {
								b.Run(phase, func(b *testing.B) {
									knowledgecache.CloseShared()
									for i := 0; i <= starts; i++ {
										load(i)
										if got := len(worker.cachedKnowledgeSkills(ctx, selected[i]).catalog.Entries()); got != size {
											b.Fatalf("fixture has %d skills, want %d", got, size)
										}
									}
									var warm time.Duration
									b.ReportAllocs()
									b.ResetTimer()
									for n := 0; n < b.N; n++ {
										b.StopTimer()
										if phase == "cold" {
											knowledgecache.CloseShared()
										} else if phase == "rebuild" || phase == "unrelated" {
											for i := 0; i < starts; i++ {
												knowledgecache.Invalidate(roots[i])
											}
										}
										start := make(chan struct{})
										var wg sync.WaitGroup
										b.StartTimer()
										for i := 0; i < starts; i++ {
											wg.Add(1)
											go func(i int) { defer wg.Done(); <-start; load(i) }(i)
										}
										if phase == "unrelated" {
											wg.Add(1)
											go func() { defer wg.Done(); <-start; t := time.Now(); load(starts); warm += time.Since(t) }()
										}
										close(start)
										wg.Wait()
									}
									b.StopTimer()
									if phase == "unrelated" {
										b.ReportMetric(float64(warm.Nanoseconds())/float64(b.N), "warm-ns/op")
									}
								})
							}
						})
					}
				})
			}
		})
	}
}
