package persistence

import "context"

type sidebarReadKey struct{}

// WithSidebarTasks includes archived and trashed rows in the shared live
// projection. Each view filters that collection by location.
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
