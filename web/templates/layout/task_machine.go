package layout

import (
	"context"
	"github.com/openvibely/openvibely/internal/machinetype"
	"github.com/openvibely/openvibely/internal/remoteid"
	templateui "github.com/openvibely/openvibely/web/templates"
	"strings"
	"sync"
)

type TaskMachine struct{ Name, Kind, Icon, Host string }
type taskMachinesKey struct{}

func WithTaskMachines(ctx context.Context, machines map[string]TaskMachine) context.Context {
	return WithTaskMachineLoader(ctx, func() map[string]TaskMachine { return machines })
}

func WithTaskMachineLoader(ctx context.Context, load func() map[string]TaskMachine) context.Context {
	machines := sync.OnceValue(load)
	ctx = templateui.WithServerDisplay(ctx, func(server string) templateui.ServerDisplay {
		m, ok := machines()[server]
		if !ok {
			return templateui.ServerDisplay{}
		}
		return templateui.ServerDisplay{Name: m.Name, Icon: ServerIcon(m.Icon, m.Kind)}
	})
	return context.WithValue(ctx, taskMachinesKey{}, machines)
}
func taskMachine(ctx context.Context, projectID string) TaskMachine {
	server, _, remote := remoteid.Split(projectID)
	if !remote {
		return TaskMachine{Name: "Local", Kind: machinetype.Local()}
	}
	if machines, ok := ctx.Value(taskMachinesKey{}).(func() map[string]TaskMachine); ok {
		if m, found := machines()[server]; found {
			return m
		}
	}
	return TaskMachine{Name: "Remote server", Kind: "server"}
}
func taskProjectLabel(ctx context.Context, projectID, name string) string {
	// Combined selector names can include the machine; the badge owns that label.
	return strings.TrimSuffix(name, " · "+taskMachine(ctx, projectID).Name)
}

// TaskServersConfigured also works for polling fragments, where the sidebar's
// connected-server catalog is not loaded.
func TaskServersConfigured(ctx context.Context) bool {
	if machines, ok := ctx.Value(taskMachinesKey{}).(func() map[string]TaskMachine); ok {
		return len(machines()) > 0
	}
	return len(RemoteServers(ctx)) > 0
}

func TaskServerName(ctx context.Context, projectID string) string {
	if _, _, remote := remoteid.Split(projectID); !remote {
		return "Local"
	}
	return taskMachine(ctx, projectID).Name
}

// TaskServerOption keeps the filter key stable even when server names change.
func TaskServerOption(ctx context.Context, projectID string) (id, label string) {
	id, remote := remoteid.ServerOf(projectID)
	if !remote {
		return "local", "Local"
	}
	load, _ := ctx.Value(taskMachinesKey{}).(func() map[string]TaskMachine)
	if load == nil {
		return id, "Remote server (" + id + ")"
	}
	machines := load()
	m, ok := machines[id]
	if !ok {
		return id, "Remote server (" + id + ")"
	}
	duplicate := m.Name == "Local"
	for otherID, other := range machines {
		if otherID != id && other.Name == m.Name {
			duplicate = true
			if other.Host == m.Host {
				return id, m.Name + " (" + id + ")"
			}
		}
	}
	if !duplicate {
		return id, m.Name
	}
	if m.Host == "" {
		m.Host = id
	}
	return id, m.Name + " (" + m.Host + ")"
}
