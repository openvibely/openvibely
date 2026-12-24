package sqlite

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/models"
)

// Negative cursors address raw stream byte boundaries; positive cursors address
// finalized item sequences. -1 means the start of the raw suffix. Both are
// private display cursors, unrelated to the live transport's absolute offset.
func readStreamDisplayTail(ctx context.Context, tx sqlExecutor, id string, before, base, end int64, budget int, result *models.DisplayTail) error {
	var indexed int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT indexed_end FROM execution_stream_page_state WHERE execution_id=?),0)`, id).Scan(&indexed); err != nil {
		return err
	}
	if before < 0 {
		limit := -(before + 1)
		var valid bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM execution_stream_groups WHERE execution_id=? AND start_offset=?) OR EXISTS(SELECT 1 FROM execution_stream_page_state WHERE execution_id=? AND indexed_end=?)`, id, limit, id, limit).Scan(&valid); err != nil {
			return err
		}
		if !valid || limit > end {
			return sql.ErrNoRows
		}
		end = limit
	}
	start := end
	used := int64(0)
	if end > indexed {
		start = indexed
		used = end - indexed
	}
	rows, err := tx.QueryContext(ctx, `SELECT start_offset,end_offset-start_offset FROM execution_stream_groups WHERE execution_id=? AND start_offset<? ORDER BY start_offset DESC`, id, min(indexed, end))
	if err != nil {
		return err
	}
	for rows.Next() {
		var pos, size int64
		if err = rows.Scan(&pos, &size); err != nil {
			break
		}
		if start < end && used+size > int64(budget) {
			break
		}
		start = pos
		used += size
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	if start > 0 || base > 0 {
		result.Before = -(start + 1)
	}
	result.Text, err = readDisplayByteRange(ctx, tx, id, base, base+start, base+end)
	return err
}
