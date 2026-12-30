package sqlitefixtures

import (
	"context"
	"strings"

	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/storefixture"
)

type ioCounter struct{ counter *testutil.SQLStatementCounter }

func NewIOCounter(counter *testutil.SQLStatementCounter) storefixture.IOCounter {
	return &ioCounter{counter: counter}
}
func (c *ioCounter) ObserveRequests(observer func(context.Context)) {
	if observer == nil {
		c.counter.SetObserver(nil)
		return
	}
	c.counter.SetObserver(func(ctx context.Context, _ string) { observer(ctx) })
}
func (c *ioCounter) ObserveReads(kind storefixture.ReadOperation, observer func(context.Context)) {
	if observer == nil {
		c.counter.SetObserver(nil)
		return
	}
	c.counter.SetObserver(func(ctx context.Context, query string) {
		q := strings.ToLower(strings.Join(strings.Fields(query), " "))
		match := false
		switch kind {
		case storefixture.ExecutionWindowRead:
			match = strings.Contains(q, "from executions where task_id = ? order by started_at desc")
		case storefixture.ExecutionMetricsRead:
			match = strings.Contains(q, "latest_started_at")
		case storefixture.AgentRead:
			match = strings.Contains(q, "from agents")
		}
		if match {
			observer(ctx)
		}
	})
}
func (c *ioCounter) Reset()                  { c.counter.Reset() }
func (c *ioCounter) SetEnabled(enabled bool) { c.counter.SetEnabled(enabled) }
func (c *ioCounter) Snapshot() storefixture.IOStats {
	statements := c.counter.Statements()
	stats := storefixture.IOStats{Requests: len(statements), ReadTextBytes: c.counter.SelectedTextBytes(), ReturnedRows: c.counter.ReturnedRows()}
	for _, statement := range statements {
		q := strings.ToLower(strings.Join(strings.Fields(statement), " "))
		// Count the physical projection after the organization ownership CTEs.
		if strings.HasPrefix(q, "with agent_configs as (") {
			if _, projection, ok := strings.Cut(q, "in (select id from agent_configs)) "); ok {
				q = projection
			}
		}
		// Inspect the outer projection after the optional access predicate.
		if strings.HasPrefix(q, "with executions as (") || strings.HasPrefix(q, "with projects as (") || strings.HasPrefix(q, "with agents as (") {
			if _, query, ok := strings.Cut(q, ") select "); ok {
				q = "select " + query
			}
		}
		q = strings.ReplaceAll(q, ", provider_connection_id, coalesce((select name from provider_connections pc where pc.id = agent_configs.provider_connection_id), ''), substr(discovered_model_json,1,16384)", "")
		if strings.Contains(q, "from agent_configs as configs where 1=1 order by name collate nocase asc, name asc, id asc") {
			stats.ModelCardReads++
		}
		if strings.Contains(q, "from agent_configs a left join oauth_connections") && strings.Contains(q, "where a.is_default = 1 limit 1") && strings.Contains(q, "api_key") && strings.Contains(q, "extra_body_json") {
			stats.ModelDefaultDetailReads++
		}
		if strings.HasPrefix(q, "select id, status") && strings.Contains(q, "from executions where id = ?") {
			stats.APIChatStatusReads++
		}
		if strings.Contains(q, "select id from tasks where id in") && strings.Contains(q, "category != ?") {
			stats.TaskMarkerReads++
		}
		if strings.Contains(q, "from executions") {
			if strings.Contains(q, "latest_started_at") && strings.Contains(q, "latest_duration_ms") {
				stats.ExecutionMetricsReads++
			}
			for _, field := range []string{"prompt_sent", "output", "error_message", "reasoning_content", "diff_output"} {
				if strings.Contains(q, field) {
					stats.ExecutionPayloadReads++
					break
				}
			}
		}
		if strings.Contains(q, "from agents") && strings.HasPrefix(q, "select id, name from agents") {
			stats.AgentLabelReads++
		}
		if strings.Contains(q, "from tasks") && strings.Contains(q, "where id = ?") {
			if strings.HasPrefix(q, "select id, project_id, category, status, agent_id, model_selection, agent_definition_id") {
				stats.ThreadMetadataReads++
			}
			if strings.Contains(q, "prompt") || strings.Contains(q, "chain_config") || strings.Contains(q, "swarm_config") {
				stats.TaskPayloadReads++
			}
		}

		if strings.Contains(q, "from tasks") {
			stats.TaskReads++
			if strings.HasPrefix(q, "select id, status from tasks") {
				stats.TaskActionReads++
			}
		}
		if q == "select exists(select 1 from automations where project_id = ? and id = ?)" ||
			(strings.HasPrefix(q, "select exists(select 1 from automations where (project_id = ? and ") && strings.HasSuffix(q, ") and id = ?)")) {
			stats.AutomationIdentityReads++
		}
		if strings.Contains(q, "automation_versions") || strings.Contains(q, "automation_nodes") || strings.Contains(q, "automation_edges") || strings.Contains(q, "automation_definition_resources") {
			stats.AutomationGraphReads++
		}
		if strings.Contains(q, "select id, project_id, automation_id, version_id, node_key, name, node_type, role, config_json") && strings.Contains(q, "from automation_nodes") {
			stats.AutomationDefinitionNodeReads++
		}

		if strings.Contains(q, "from automations a") && strings.Contains(q, "limit ? offset ?") {
			stats.AutomationPageReads++
		}
		if strings.Contains(q, "where a.project_id = ? and a.id = ?") || (strings.Contains(q, "from automations a") && strings.Contains(q, "where (a.project_id = ?") && strings.Contains(q, ") and a.id = ? and v.state")) {
			stats.AutomationDirectReads++
		}
		if strings.Contains(q, "selected_automations(automation_id) as (values") {
			stats.AutomationSelectedMetricsReads++
		}
		if strings.HasPrefix(q, "update automations") {
			stats.AutomationHealthWrites++
		}
		if strings.Contains(q, "from agents") {
			projection := strings.SplitN(q, " from agents", 2)[0]
			if strings.Contains(projection, "system_prompt") {
				stats.AgentDetailReads++
			} else if strings.Contains(projection, "coalesce(key, '')") && strings.Contains(projection, "coalesce(project_id, '')") {
				stats.AgentReferenceReads++
			}
		}
		if strings.Contains(q, "from automation_versions") {
			stats.AutomationVersionReads++
		}
		if strings.Contains(q, "from automation_nodes") {
			stats.AutomationNodeReads++
		}
		if strings.Contains(q, "from automation_edges") {
			stats.AutomationEdgeReads++
		}
		if strings.Contains(q, "select adr.id, adr.project_id") {
			stats.AutomationResourceReads++
		}
		if strings.Contains(q, "from automation_graph_metadata") {
			stats.AutomationMetadataReads++
		}

		if strings.HasPrefix(q, "insert ") || strings.HasPrefix(q, "update ") || strings.HasPrefix(q, "delete ") {
			stats.MutationRequests++
			if strings.Contains(q, "select 1 from agents where id=? and (project_id") {
				stats.AgentOwnershipChecks++
			} else if strings.Contains(q, "agents") || strings.Contains(q, "agent_lifecycle_hooks") {
				stats.AgentDeclarationMutationRequests++
			}
		}
		if strings.HasPrefix(q, "select ") {
			if strings.Contains(q, " from agents where coalesce(generated_status, 'user_edited') <> 'archived' order by name collate nocase asc, name asc, id asc limit ? offset ?") {
				stats.AgentPageReads++
			}
			if strings.Contains(q, " from agents where coalesce(generated_status, 'user_edited') <> 'archived' order by name asc") && !strings.Contains(q, " limit ? offset ?") {
				stats.UnboundedAgentListReads++
			}

			if strings.Contains(q, "from executions") {
				if strings.Contains(q, "order by started_at desc, rowid desc limit ?") {
					stats.ExecutionWindowReads++
				}
				if strings.Contains(q, "order by started_at asc") && !strings.Contains(q, " limit ") {
					stats.UnboundedExecutionHistoryReads++
				}
			}
			if strings.Contains(q, " from schedules ") {
				stats.ScheduleReads++
			}
			if strings.Contains(q, "from agents") {
				if strings.Contains(q, "select 1 from agents where id=? and (project_id") {
					stats.AgentOwnershipChecks++
				} else {
					stats.AgentReads++
				}
			}
			if strings.Contains(q, " from projects") {
				stats.ProjectReads++
			}
			if strings.Contains(q, " from alerts") {
				stats.AlertReads++
			}
			if strings.Contains(q, "from executions") {
				stats.ExecutionReads++
			}
			if strings.Contains(q, "from executions") && strings.Contains(q, "count(*)") {
				stats.ExecutionCountReads++
			}
			if strings.Contains(q, "from executions") && strings.Contains(q, "order by started_at asc, rowid asc limit ? offset ?") {
				stats.ExecutionPageReads++
			}
			if strings.Contains(q, "from agent_configs") {
				if strings.HasPrefix(q, "select id, name, provider, model, is_default, auth_method, max_workers, worker_timeout") {
					if strings.Contains(q, "where name = ? collate nocase") {
						stats.ModelRuntimeLookupReads++
					} else if strings.Contains(q, "order by is_default desc, name asc") {
						stats.ModelRuntimeListReads++
					}
				}
				if strings.HasPrefix(q, "select id, name, provider, model, is_default, auto_start_tasks, auth_method from agent_configs") {
					stats.ModelCreationSelectionReads++
				}
			}
		}

		projectQuery := strings.ReplaceAll(q, "from projects where id != '__all_projects__'", "from projects")
		if projectQuery == "select id, name, max_workers from projects order by is_default desc, name asc" {
			stats.ProjectCapacityReads++
		} else if strings.Contains(q, "from projects") && strings.Contains(q, "order by is_default desc, name asc") && projectQuery != "select id, name, is_default from projects order by is_default desc, name asc, id asc" {
			stats.ProjectOtherOrderedReads++
		}
		if strings.HasPrefix(q, "select project_id, count(*) from tasks where archived_at is null and trashed_at is null and category = 'active' and status in ('pending', 'queued')") && strings.HasSuffix(q, "group by project_id") {
			stats.PendingProjectCountReads++
		}
		if strings.Contains(q, "from agents") && !strings.Contains(q, "system_prompt") && !strings.Contains(q, "description") && strings.Contains(q, "select id, name,") {
			stats.AgentTaskUIReads++
		}
		if strings.HasPrefix(q, "select ") && strings.Contains(q, "from agent_configs") {
			if strings.HasPrefix(q, "select id, name, model, max_workers from agent_configs") {
				stats.ModelWorkerReads++
			}
			if strings.HasPrefix(q, "select id, name, model, is_default from agent_configs") {
				stats.ModelBadgeReads++
			}
			if strings.HasPrefix(q, "select a.id, a.name, a.provider, a.model, a.reasoning_effort,") {
				stats.ModelDetailReads++
			}
			if (strings.HasPrefix(q, "select id, name, provider, model, is_default, auth_method from agent_configs order by is_default desc, name asc") || strings.HasPrefix(q, "select id, name, provider, model, is_default, auth_method from agent_configs where discovery_visible=1 or is_default=1 order by is_default desc, name asc")) || strings.HasPrefix(q, "select id, name, provider, model, auth_method, is_default, case when coalesce(api_key, '')") || strings.HasPrefix(q, "select a.id, a.name, a.provider, a.model, a.reasoning_effort,") {
				stats.NewTaskSelectionReads++
			}

			if strings.HasPrefix(q, "select exists(select 1 from agent_configs where id=? and org_id is not") {
				stats.ModelOwnershipChecks++
			} else {
				stats.ModelReads++
			}
			if (strings.Contains(q, "from agent_configs order by is_default desc, name asc") || strings.Contains(q, "from agent_configs where discovery_visible = 1 or is_default = 1 order by is_default desc, name asc") || strings.Contains(q, "from agent_configs where discovery_visible=1 or is_default=1 order by is_default desc, name asc")) || strings.Contains(q, "from agent_configs a ") && strings.Contains(q, "order by a.is_default desc, a.name asc") {
				stats.ModelCatalogReads++
			}
			if strings.HasPrefix(q, "select id, name, model, provider, preset_slug, reasoning_effort, service_tier, is_default") {
				stats.ModelPickerReads++
			}
			if (strings.Contains(q, " from agent_configs order by is_default desc, name asc") || strings.Contains(q, "from agent_configs a ") && strings.Contains(q, "order by a.is_default desc, a.name asc")) && strings.Contains(q, "api_key") {
				stats.ModelFullCatalogReads++
			}
			projection := strings.Split(q, " from agent_configs")[0]
			if projection == "select id, name, provider, model, is_default, auth_method" || strings.HasPrefix(projection, "select id, name, provider, model, auth_method, is_default,") {
				stats.ModelSelectionReads++
			}
		}
		if strings.Contains(q, "substr(t.prompt") {
			stats.TaskContextReads++
		}
		if strings.Contains(q, "update tasks ") || strings.HasPrefix(q, "insert into tasks ") || strings.HasPrefix(q, "delete from tasks ") {
			stats.TaskWrites++
		}
		if strings.HasPrefix(q, "update executions ") || strings.HasPrefix(q, "insert into executions ") || strings.HasPrefix(q, "delete from executions ") {
			stats.ExecutionWrites++
		}
		if strings.HasPrefix(q, "select ") && strings.Contains(q, "from slack_authorized_users") {
			stats.SlackAuthorizationReads++
		}
		if strings.HasPrefix(q, "select ") && strings.Contains(q, "from app_settings where key =") {
			stats.SettingsSingleReads++
		}
		if strings.HasPrefix(q, "pragma busy_timeout") {
			stats.BusyTimeoutStatements++
		}
		if strings.HasPrefix(q, "select ") && (strings.Contains(q, "from app_settings where key in") || (strings.HasPrefix(q, "select key, value from (select key,value from app_settings where") && strings.Contains(q, ") where key in ("))) {
			stats.SettingsSnapshotReads++
		}
		if strings.HasPrefix(q, "select ") && strings.Contains(projectQuery, "from projects order by") {
			stats.ProjectCatalogReads++
		}
		if strings.HasPrefix(q, "select ") && strings.Contains(q, "from telegram_authorized_users") {
			stats.TelegramAuthorizationReads++
		}
		if strings.HasPrefix(q, "select ") && strings.Contains(q, "from github_authorized_actors") {
			stats.GitHubAuthorizationReads++
		}
		if strings.Contains(q, "from executions where task_id = ?") && strings.Contains(q, "prompt_sent") && strings.Contains(q, "output") {
			stats.ExecutionHistoryReads++
		}
	}
	return stats
}
