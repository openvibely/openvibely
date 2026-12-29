package persistence

import "context"

type sidebarReadKey struct{}

// WithSidebarTasks includes archived rows in the compact board projection used
// by the sidebar and its live collection. Trash stays out of both projections.
func WithSidebarTasks(ctx context.Context) context.Context {
	return context.WithValue(ctx, sidebarReadKey{}, true)
}
func SidebarTasks(ctx context.Context) bool { return ctx.Value(sidebarReadKey{}) == true }

type inventoryReadKey struct{}

// WithTaskInventory includes retained rows in resource ownership checks and single-task inspectors.
// It does not change project access checks or board lists.
func WithTaskInventory(ctx context.Context) context.Context {
	return context.WithValue(ctx, inventoryReadKey{}, true)
}
func TaskInventory(ctx context.Context) bool { return ctx.Value(inventoryReadKey{}) == true }
