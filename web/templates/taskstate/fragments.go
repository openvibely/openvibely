package taskstate

import (
	"context"
	"html"
	"io"
	"strings"

	"github.com/a-h/templ"
)

// Fragments separates the ordered layout from the task surfaces. Ordinary HTTP
// renders use the same components inline, without adding wrappers to the DOM.
type Fragments map[string]string
type fragmentKey struct{}

func (f Fragments) Render(ctx context.Context, component templ.Component) (string, error) {
	var out strings.Builder
	err := component.Render(context.WithValue(ctx, fragmentKey{}, f), &out)
	return out.String(), err
}

func Fragment(id string, component templ.Component) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		fragments, ok := ctx.Value(fragmentKey{}).(Fragments)
		if !ok {
			return component.Render(ctx, w)
		}
		var out strings.Builder
		if err := component.Render(ctx, &out); err != nil {
			return err
		}
		fragments[id] = out.String()
		_, err := io.WriteString(w, `<template data-task-slot="`+html.EscapeString(id)+`"></template>`)
		return err
	})
}
