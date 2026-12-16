package layout

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestTaskPaneRequestsUseSourceProject(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	var buf bytes.Buffer
	if err := Sidebar(nil, "").Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	start := strings.Index(html, "document.addEventListener('htmx:configRequest'")
	if start < 0 {
		t.Fatal("missing request scope handler")
	}
	end := strings.Index(html[start:], "document.addEventListener('htmx:pushedIntoHistory'")
	if end < 0 {
		t.Fatal("missing handler boundary")
	}
	script := `
 const assert=require('node:assert/strict');
 const location=global.location={href:'http://localhost/tasks/left?project_id=browsing',origin:'http://localhost'};
 const window=global.window={location,openVibelyIsAggregateProject:()=>false};
 const sel={value:'browsing'};
 let configure;
 const document={addEventListener:(name,fn)=>{configure=fn}};
 ` + html[start:start+end] + `
 for (const project of ['project-left','r-0123456789abcdef-project-right',null]) {
  for (const verb of ['get','post','patch','delete']) {
   const owner=project?{dataset:{projectId:project,taskId:'task'}}:null;
   const source={closest:()=>owner};
   const detail={elt:source,verb,path:'/tasks/task/thread',parameters:{}};
   configure({detail,target:source});
   const url=new URL(detail.path,location.href);
   assert.equal(url.searchParams.get('project_id')||detail.parameters.project_id,project||'browsing');
   const explicit={elt:source,verb,path:'/tasks/task/thread?project_id=explicit',parameters:{}};
   configure({detail:explicit,target:source});
   assert.equal(new URL(explicit.path,location.href).searchParams.get('project_id'),'explicit');
   assert.equal(explicit.parameters.project_id,undefined);
  }
 }
 `
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("source project routing: %v\n%s", err, output)
	}
}
