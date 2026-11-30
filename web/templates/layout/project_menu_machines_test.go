package layout

import (
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/remoteid"
)

func TestProjectMenuMachineIndicators(t *testing.T) {
	remote := remoteid.ID("0123456789abcdef", "project")
	ctx := WithTaskMachines(context.Background(), map[string]TaskMachine{"0123456789abcdef": {Name: "Oldmac", Icon: "spider"}})
	group := SharedProject{ID: "group", Name: "Repository", Members: []SharedMember{
		{ID: remote, Machine: "Oldmac"},
		{ID: "local", Machine: "This computer"},
		{ID: remoteid.ID("0123456789abcdef", "second-copy"), Machine: "Oldmac"},
	}}
	var out strings.Builder
	if err := sharedProjectGroup([]SharedProject{group}, "group").Render(ctx, &out); err != nil {
		t.Fatal(err)
	}
	html := out.String()
	if !strings.Contains(html, `aria-label="Multiple servers"`) || !strings.Contains(html, `>Local</span>`) {
		t.Fatal("missing section or Local badge")
	}
	if strings.Count(html, `aria-label="Oldmac"`) != 1 || strings.Count(html, "<svg") != 1 {
		t.Fatal("expected one remote icon despite multiple copies")
	}
	if strings.Contains(html, ">This computer, Oldmac<") || strings.Contains(html, ">Oldmac</span>") {
		t.Fatal("legacy machine text rendered")
	}
	out.Reset()
	if err := remoteProjectGroups([]RemoteServer{{ID: "0123456789abcdef", Name: "Oldmac", Projects: []RemoteProject{{ID: remote, Name: "Remote project"}}}}, remote).Render(ctx, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "<svg") || strings.Contains(out.String(), ">Local</span>") || strings.Contains(out.String(), ">Oldmac</span>") {
		t.Fatal("remote-only row must use icon without machine badge")
	}
}
