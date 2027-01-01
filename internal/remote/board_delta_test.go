package remote

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestBoardDeltaRoundTrip(t *testing.T) {
	var owner, client BoardSnapshots
	base := ""
	read := Read{Store: "Tasks", Method: "ListBoardByProjectWithCategorySorts", Scope: []string{"project"}, BoardBase: &base}
	key := read.boardKey()
	var rev uint64
	exchange := func(rows []models.Task, count int) *BoardDelta {
		t.Helper()
		rev++
		rows = slices.Clone(rows)
		for i := range rows {
			rows[i].BoardRevision = rev
		}
		r := owner.reply(read, rows)
		require.Empty(t, r.Error)
		var sent []models.Task
		if len(r.Values) > 0 {
			require.NoError(t, Decode(r.Values, &sent))
		}
		require.Len(t, sent, count)
		result, err := client.restore(key, client.get(key), r)
		require.NoError(t, err)
		var got []models.Task
		require.NoError(t, Decode(result.Values, &got))
		require.Equal(t, rows, got)
		base = r.BoardDelta.Version
		return r.BoardDelta
	}
	rows := make([]models.Task, 100)
	for i := range rows {
		rows[i].ID = fmt.Sprint(i)
	}
	exchange(rows, 100)
	rows[33].Title = "renamed"
	require.Empty(t, exchange(rows, 1).Positions)
	rows = slices.Delete(rows, 72, 73)
	require.Equal(t, []string{"72"}, exchange(rows, 0).Removed)
	rows = slices.Insert(rows, 4, models.Task{ID: "new"})
	require.Equal(t, map[string]int{"new": 4}, exchange(rows, 1).Positions)
	slices.Reverse(rows)
	exchange(rows, 0)
	rows = append(slices.Delete(rows, 3, 10), models.Task{ID: "next"})
	rows[1], rows[14] = rows[14], rows[1]
	rows[14].Title = "moved and edited"
	exchange(rows, 2)
	exchange(nil, 0)
	exchange(rows, len(rows))
	// Reusing a version from a different project or sort must yield a snapshot.
	other := read
	other.Scope = []string{"other"}
	require.Empty(t, owner.reply(other, rows).BoardDelta.Base)
	other = read
	other.Args = []byte("different sort")
	require.Empty(t, owner.reply(other, rows).BoardDelta.Base)
}

func TestBoardDeltaConcurrentReaders(t *testing.T) {
	var cache BoardSnapshots
	key := [32]byte{1}
	finish, err := cache.begin(t.Context(), key)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = cache.begin(ctx, key)
	require.ErrorIs(t, err, context.Canceled)
	release, err := cache.begin(t.Context(), [32]byte{2})
	require.NoError(t, err)
	release()
	finish()
	release, err = cache.begin(t.Context(), key)
	require.NoError(t, err)
	release()
	require.Empty(t, cache.reading)
}

func TestSidebarAndBoardUseSeparateSnapshots(t *testing.T) {
	board := Read{Store: "Tasks", Method: "ListBoardByProjectWithCategorySorts"}
	sidebar := board
	sidebar.Sidebar = true
	require.NotEqual(t, board.boardKey(), sidebar.boardKey())
}
