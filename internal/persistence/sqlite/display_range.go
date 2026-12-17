package sqlite

import (
	"context"
	"database/sql"
	"strings"
)

// Byte offsets in live cursors span both the display projection and raw suffix.
// All three expressions bind the execution ID as ?1.
const structuredSizeSQL = `COALESCE((SELECT end_bytes FROM execution_display_groups WHERE execution_id=?1 ORDER BY first_position DESC,first_item DESC LIMIT 1),0)`
const streamSizeSQL = `COALESCE((SELECT end_offset FROM execution_stream_text WHERE execution_id=?1 ORDER BY end_offset DESC LIMIT 1),0)`
const displaySizesSQL = structuredSizeSQL + `,` + streamSizeSQL

const displayGroupAtSQL = `SELECT first_position,first_item,end_bytes-byte_count FROM execution_display_groups WHERE execution_id=? AND end_bytes>? ORDER BY end_bytes LIMIT 1`

// Completed pages also need the first sequence for the next cursor. Byte
// ranges only need the projected text and stop as soon as the interval is full.
const displayPartsSQL = displayItemTextSQL + ` AS part
 FROM conversation_items head JOIN conversation_items base ON base.sequence=COALESCE(NULLIF(head.snapshot_sequence,0),head.sequence)
 WHERE head.execution_id=? AND head.generation=0 AND head.lane='display' AND head.is_current=1 AND head.operation!='remove'
 AND (head.position,head.item_id)>=(?,?)`
const displayOrderSQL = ` ORDER BY head.position,head.item_id`
const displayHeadsSQL = `SELECT ` + displayPartsSQL + displayOrderSQL

// Trim both edges in SQLite. A single legacy chunk can span many pages.
const displayRawSQL = `SELECT substr(CAST(text AS BLOB),
 max(1,?2-end_offset+length(CAST(text AS BLOB))+1),
 ?3-max(?2,end_offset-length(CAST(text AS BLOB)))) AS part
 FROM execution_stream_text WHERE execution_id=?1 AND end_offset>?2 ORDER BY end_offset`

// readDisplayByteRange reads [start,end) in absolute bytes. The structured
// prefix ends at structured. A checkpoint can fall inside a display item.
func readDisplayByteRange(ctx context.Context, tx sqlExecutor, id string, structured, start, end int64) (string, error) {
	var out strings.Builder
	read := func(skip, size int64, q string, args ...any) error {
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for size > 0 && rows.Next() {
			var part sql.RawBytes
			if err := rows.Scan(&part); err != nil {
				return err
			}
			if skip >= int64(len(part)) {
				skip -= int64(len(part))
				continue
			}
			part = part[skip:]
			skip = 0
			n := min(size, int64(len(part)))
			out.Write(part[:n])
			size -= n
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if size != 0 {
			return sql.ErrNoRows
		}
		return nil
	}
	out.Grow(int(end - start))
	if start < structured && start < end {
		var pos, base int64
		var item string
		if err := tx.QueryRowContext(ctx, displayGroupAtSQL, id, start).Scan(&pos, &item, &base); err != nil {
			return "", err
		}
		if err := read(start-base, min(end, structured)-start, displayHeadsSQL, id, pos, item); err != nil {
			return "", err
		}
	}
	if end > structured {
		off := max(start-structured, 0)
		if err := read(0, end-structured-off, displayRawSQL, id, off, end-structured); err != nil {
			return "", err
		}
	}
	return out.String(), nil
}
