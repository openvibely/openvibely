package handler

import (
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/components"
)

const breadcrumbSelectorLimit = 20

// GetBreadcrumbSelectorResults renders one bounded, project-scoped resource search.
func (h *Handler) GetBreadcrumbSelectorResults(c echo.Context) error {
	projectID := strings.TrimSpace(c.QueryParam("project_id"))
	if projectID == "" || h.projectSvc == nil {
		return echo.NewHTTPError(http.StatusNotFound, "selector unavailable")
	}
	project, err := h.projectSvc.GetByID(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	if project == nil && h.virtualProject(c.Request().Context(), projectID) == nil {
		return echo.NewHTTPError(http.StatusNotFound, "selector unavailable")
	}

	currentID := strings.TrimSpace(c.QueryParam("current_id"))
	search := strings.TrimSpace(c.QueryParam("search"))
	scheduleOnly := c.QueryParam("from") == "schedule"
	var kind string
	var items []models.BreadcrumbSelectorItem
	switch c.Param("resource") {
	case "tasks":
		kind = "Task"
		if h.taskSvc == nil {
			return echo.NewHTTPError(http.StatusServiceUnavailable, "selector unavailable")
		}
		ctx := c.Request().Context()
		if origin := c.QueryParam("mention_project"); origin != "" && models.IsSharedProjectID(projectID) {
			shared := h.sharedProject(ctx, projectID)
			if shared == nil || !sharedHasMember(shared, origin) {
				return echo.NewHTTPError(http.StatusNotFound, "selector unavailable")
			}
			// Keep the exact active checkout and one transfer destination per other machine.
			ids := shared.MachineProjectIDs()
			owner, _ := remoteid.ServerOf(origin)
			for i, id := range ids {
				if server, _ := remoteid.ServerOf(id); server == owner {
					ids[i] = origin
					break
				}
			}
			ctx = models.WithScopeProjects(ctx, ids)
		}
		items, err = h.taskSvc.ListBreadcrumbSelector(ctx, projectID, search, currentID, scheduleOnly, breadcrumbSelectorLimit+1)
	case "custom-pages":
		kind = "Custom page"
		instances, listErr := h.pluginNavigation(c.Request().Context(), projectID)
		if listErr != nil {
			return listErr
		}
		for _, instance := range instances {
			if accessErr := h.requirePageAccess(c.Request().Context(), instance.ProjectID, authz.View); accessErr != nil {
				if errors.Is(accessErr, authz.ErrDenied) {
					continue
				}
				return accessErr
			}
			if search != "" && !strings.Contains(strings.ToLower(instance.Title), strings.ToLower(search)) {
				continue
			}
			items = append(items, models.BreadcrumbSelectorItem{ID: instance.InstanceID, Name: instance.Title, ProjectID: instance.ProjectID})
		}

	case "automations":
		kind = "Automation"
		if h.automationGraphSvc == nil {
			return echo.NewHTTPError(http.StatusServiceUnavailable, "selector unavailable")
		}
		items, err = h.automationGraphSvc.ListBreadcrumbSelector(c.Request().Context(), projectID, search, currentID, breadcrumbSelectorLimit+1)
	default:
		return echo.NewHTTPError(http.StatusNotFound, "selector unavailable")
	}
	if err != nil {
		return err
	}
	if models.IsAggregateProject(projectID) || kind == "Custom page" {
		sortBreadcrumbItems(items, currentID, search, kind)
	}
	items, hasMore := trimBreadcrumbSelectorItems(items, breadcrumbSelectorLimit, currentID)
	for i := range items {
		items[i].URL = breadcrumbSelectorItemURL(c.Param("resource"), items[i].ID, projectID, c.QueryParam("tab"), c.QueryParam("view"), c.QueryParam("from"), c.QueryParam("automation_id"), c.QueryParam("automation_name"))
	}
	if kind == "Task" && c.QueryParam("people") == "1" && h.alertSvc != nil {
		// Task links can span shared checkouts. Usernames belong to the sending project only.
		origin := c.QueryParam("mention_project")
		if origin == "" || (origin != projectID && !models.IsSharedProjectID(projectID)) || models.IsAggregateProject(origin) {
			return echo.NewHTTPError(http.StatusNotFound, "selector unavailable")
		}
		people, lookupErr := h.alertSvc.ListMentionPeople(c.Request().Context(), origin, search)
		if lookupErr != nil {
			return lookupErr
		}
		return render(c, http.StatusOK, components.MentionResults(people, items, hasMore, projectID))
	}
	if kind == "Task" && currentID != "" && h.alertSvc != nil {
		subscribed, subErr := h.alertSvc.TaskSubscribed(c.Request().Context(), currentID)
		if subErr == nil {
			return render(c, http.StatusOK, components.SubscribedTaskBreadcrumb(currentID, subscribed, items, hasMore, search != "", projectID))
		}
	}
	return render(c, http.StatusOK, components.BreadcrumbSelectorResults(kind, currentID, items, hasMore, search != "", projectID))
}

func trimBreadcrumbSelectorItems(items []models.BreadcrumbSelectorItem, limit int, currentID string) ([]models.BreadcrumbSelectorItem, bool) {
	if limit <= 0 || len(items) <= limit {
		return items, false
	}
	hasMore := true
	visible := items[:limit]
	if currentID == "" || breadcrumbSelectorItemsContainID(visible, currentID) {
		return visible, hasMore
	}
	for _, item := range items[limit:] {
		if item.ID != currentID {
			continue
		}
		visible = append([]models.BreadcrumbSelectorItem(nil), visible...)
		visible[len(visible)-1] = item
		return visible, hasMore
	}
	return visible, hasMore
}

func breadcrumbSelectorItemsContainID(items []models.BreadcrumbSelectorItem, id string) bool {
	for _, item := range items {
		if item.ID == id {
			return true
		}
	}
	return false
}

func breadcrumbSelectorItemURL(resource, id, projectID, tab, view, from, automationID, automationName string) string {
	values := url.Values{"project_id": {projectID}}
	path := "/automations/" + url.PathEscape(id)
	if resource == "custom-pages" {
		path = "/p/" + url.PathEscape(id)
	} else if resource == "tasks" {
		path = "/tasks/" + url.PathEscape(id)
		switch tab {
		// Only carry the main workspace view between tasks. Inspector tabs
		// belong to each task's saved preference, not the outgoing task.
		case "chat", "changes":
			values.Set("tab", tab)
		}
		switch from {
		case "schedule", "chat", "alerts":
			values.Set("from", from)
		case "automation":
			values.Set("from", "automation")
			if automationID != "" {
				values.Set("automation_id", automationID)
			}
			if automationName != "" {
				values.Set("automation_name", automationName)
			}
		}
	} else if view == "edit" {
		path += "/builder"
	}
	return path + "?" + values.Encode()
}

// Match each store's ranking after combining results from multiple servers.
func sortBreadcrumbItems(items []models.BreadcrumbSelectorItem, currentID, search, kind string) {
	search = strings.ToLower(strings.TrimSpace(search))
	rank := func(item models.BreadcrumbSelectorItem) int {
		if kind != "Task" {
			if item.ID == currentID {
				return 0
			}
			return 1
		}
		if item.Status == models.StatusRunning {
			if item.ID == currentID {
				return 0
			}
			return 1
		}
		if item.ID == currentID {
			return 2
		}
		return 3
	}
	match := func(name string) int {
		name = strings.ToLower(name)
		if search == "" || name == search {
			return 0
		}
		if strings.HasPrefix(name, search) {
			return 1
		}
		return 2
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if rank(a) != rank(b) {
			return rank(a) < rank(b)
		}
		if match(a.Name) != match(b.Name) {
			return match(a.Name) < match(b.Name)
		}
		if kind == "Custom page" && !strings.EqualFold(a.Name, b.Name) {
			return strings.ToLower(a.Name) < strings.ToLower(b.Name)
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		return a.ID < b.ID
	})
}
