//go:build ignore

// Print a go test -run expression for handler tests that call a Chrome
// lookup helper, directly or through other test helpers.
package main

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"log"
	"path/filepath"
	"slices"
	"strings"
)

func main() {
	pkg, err := build.ImportDir("internal/handler", 0)
	if err != nil {
		log.Fatal(err)
	}
	callers := make(map[string][]string)
	for _, name := range pkg.TestGoFiles {
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(pkg.Dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			log.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Body == nil {
				continue
			}
			for call := range ast.Preorder(fn.Body) {
				if expr, ok := call.(*ast.CallExpr); ok {
					if id, ok := expr.Fun.(*ast.Ident); ok {
						callers[id.Name] = append(callers[id.Name], fn.Name.Name)
					}
				}
			}
		}
	}

	queue := []string{"findChromeForBrowserTest", "handlerTestChromePath"}
	seen := make(map[string]bool)
	var tests []string
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		if strings.HasPrefix(name, "Test") {
			tests = append(tests, name)
			continue
		}
		queue = append(queue, callers[name]...)
	}
	if len(tests) == 0 {
		log.Fatal("no handler browser tests found")
	}
	slices.Sort(tests)
	fmt.Printf("^(%s)$\n", strings.Join(tests, "|"))
}
