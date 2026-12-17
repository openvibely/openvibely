package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding"
	"fmt"
	"hash"
	"strconv"
	"strings"

	markers "github.com/openvibely/openvibely/internal/llm/transcript"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence/displayindex"
	"github.com/openvibely/openvibely/internal/transcript"
)

// Byte offsets in live cursors span both the display projection and raw suffix.
const displaySizesSQL = `
 COALESCE((SELECT end_bytes FROM execution_display_groups WHERE execution_id=?1 ORDER BY first_position DESC,first_item DESC LIMIT 1),0),
 COALESCE((SELECT end_offset FROM execution_stream_text WHERE execution_id=?1 ORDER BY end_offset DESC LIMIT 1),0)`
const runningSizesSQL = `SELECT ` + displaySizesSQL

const displayGroupAtSQL = `SELECT first_position,first_item,end_bytes-byte_count FROM execution_display_groups WHERE execution_id=? AND end_bytes>? ORDER BY end_bytes LIMIT 1`

// Seek the containing group, then stop as soon as the byte interval is covered.
// A checkpoint can fall inside a structured item (e.g. a text snapshot containing markers).
const runningHeadsSQL = `SELECT ` + displayItemTextSQL + ` AS part
 FROM conversation_items head JOIN conversation_items base ON base.sequence=COALESCE(NULLIF(head.snapshot_sequence,0),head.sequence)
 WHERE head.execution_id=? AND head.generation=0 AND head.lane='display' AND head.is_current=1 AND head.operation!='remove'
 AND (head.position,head.item_id)>=(?,?) ORDER BY head.position,head.item_id`
const runningRawSQL = `SELECT substr(CAST(text AS BLOB),max(1,?2-end_offset+length(CAST(text AS BLOB))+1)) AS part
 FROM execution_stream_text WHERE execution_id=?1 AND end_offset>?2 ORDER BY end_offset`

func runningRange(ctx context.Context, tx sqlExecutor, id string, structured, start, end int64) (string, error) {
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
		if err := read(start-base, min(end, structured)-start, runningHeadsSQL, id, pos, item); err != nil {
			return "", err
		}
	}
	if end > structured {
		off := max(start-structured, 0)
		if err := read(0, end-structured-off, runningRawSQL, id, off); err != nil {
			return "", err
		}
	}
	return out.String(), nil
}

// Each interval has at least 38 complete parser items. Taking two whole
// intervals before the partial one guarantees the original 75-item lookback.
const checkpointItems = (runningItemTarget + 1) / 2
const checkpointBatch = 64 << 10

// The serialized SHA state is internal. The external revision is still the
// SHA-256 of the exact prefix, including after appends and finalization.
func runningCheckpoint(ctx context.Context, tx sqlExecutor, id string, end int64, skip int) (int64, hash.Hash, int64, error) {
	var offset, next int64
	var state []byte
	h := sha256.New()
	err := tx.QueryRowContext(ctx, `SELECT byte_offset,hash_state,next_scan FROM execution_display_checkpoints WHERE execution_id=? AND byte_offset<=? ORDER BY byte_offset DESC LIMIT 1 OFFSET ?`, id, end, skip).Scan(&offset, &state, &next)
	if err == sql.ErrNoRows {
		return 0, h, checkpointBatch, nil
	}
	if err != nil {
		return 0, nil, 0, err
	}
	if err = h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err != nil {
		return 0, sha256.New(), checkpointBatch, nil
	}
	return offset, h, next, nil
}

// Never resume parsing across pending calls, compaction or ambiguous Markdown.
// Unfinished groups remain part of the suffix. Back off when a growing block
// cannot be sealed, rather than parsing it on every token.
func refreshRunningIndex(ctx context.Context, tx sqlExecutor, id string, batch *displayindex.StreamBatch) error {
	var structured, raw int64
	if err := tx.QueryRowContext(ctx, runningSizesSQL, id).Scan(&structured, &raw); err != nil {
		return err
	}
	end := structured + raw
	if end < checkpointBatch {
		return nil
	}
	base, h, next, err := runningCheckpoint(ctx, tx, id, end, 0)
	if err != nil || end < next {
		return err
	}
	if batch != nil && batch.Start+structured == base && int64(len(batch.Text)) == end-base {
		return sealRunningIndex(ctx, tx, id, base, h, batch.Text, batch.Items)
	}
	source, err := runningRange(ctx, tx, id, structured, base, end)
	if err != nil {
		return err
	}
	return sealRunningIndex(ctx, tx, id, base, h, source, transcript.ParseDisplay(source))
}

func sealRunningIndex(ctx context.Context, tx sqlExecutor, id string, base int64, h hash.Hash, source string, items []transcript.DisplayItem) error {
	open, offset, last, count := 0, 0, 0, 0
	save := func(next int) error {
		state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO execution_display_checkpoints(execution_id,byte_offset,hash_state,next_scan)
 VALUES(?,?,?,?) ON CONFLICT(execution_id,byte_offset) DO UPDATE SET next_scan=excluded.next_scan,hash_state=excluded.hash_state`, id, base+int64(last), state, base+int64(next))
		return err
	}
	pending := map[string]int{}
	compacting := false
scan:
	for _, it := range items {
		size := len(it.Prefix) + len(it.Text) + len(it.Suffix)
		if !it.Complete {
			break
		}
		offset += size
		count++
		name := runningToolName(it.Name)
		switch it.Type {
		case "text":
			if runningUnstableText(it.Text) {
				break scan
			}
		case "using":
			pending[name]++
			open++
		case "tool_result":
			if pending[name] > 0 {
				pending[name]--
				open--
			}
		case "compaction":
			compacting = it.State == "started"
		}
		if count < checkpointItems || open != 0 || compacting || it.Type == "text" || source[offset-1] != '\n' {
			continue
		}
		// ParseDisplay finds code ranges across the whole source, even inside
		// tool bodies. Only discard a prefix if future Markdown cannot change it.
		part := source[last:offset]
		if (strings.Contains(part, "`") || strings.Contains(part, "~~~")) && (markers.UnclosedMarkdownFence(part) != "" || runningOpenTicks(part)) {
			break
		}
		h.Write([]byte(part))
		last = offset
		count = 0
		if err := save(last + checkpointBatch); err != nil {
			return err
		}
	}
	if remaining := len(source) - last; remaining >= checkpointBatch {
		return save(len(source) + remaining)
	}
	return nil
}

func indexedRunningWindow(ctx context.Context, tx sqlExecutor, id string, before int64, budget int, revision string) (models.DisplayTail, error) {
	var empty models.DisplayTail
	var structured, raw int64
	if err := tx.QueryRowContext(ctx, runningSizesSQL, id).Scan(&structured, &raw); err != nil {
		return empty, err
	}
	total := structured + raw
	if before < 0 || before > total {
		return empty, sql.ErrNoRows
	}
	end := before
	if end == 0 {
		end = total
	}
	n := total
	var expected string
	if revision != "" {
		fields := strings.Split(revision, "-")
		if len(fields) != 3 || fields[0] != "live" {
			return empty, sql.ErrNoRows
		}
		expected = fields[2]
		var err error
		n, err = strconv.ParseInt(fields[1], 10, 64)
		if err != nil || n < 0 || n > total {
			return empty, sql.ErrNoRows
		}
	}
	base, h, _, err := runningCheckpoint(ctx, tx, id, end, 2)
	if err != nil {
		return empty, err
	}
	// No usable seek point for this initial window (old rows, a short
	// response, or unresolved context). Keep the contiguous parser as fallback.
	if base == 0 && end == total {
		var output string
		if err := tx.QueryRowContext(ctx, `SELECT `+displayOutputSQL+` FROM executions WHERE id=?`, id).Scan(&output); err != nil {
			return empty, err
		}
		return runningDisplayWindow(output, before, budget, revision)
	}
	source, err := runningRange(ctx, tx, id, structured, base, end)
	if err != nil {
		return empty, err
	}
	if n >= base && n <= end {
		h.Write([]byte(source[:n-base]))
	} else {
		// A page cursor authenticates the original snapshot, not just this page.
		start, digest, _, err := runningCheckpoint(ctx, tx, id, n, 0)
		if err != nil {
			return empty, err
		}
		suffix, err := runningRange(ctx, tx, id, structured, start, n)
		if err != nil {
			return empty, err
		}
		digest.Write([]byte(suffix))
		h = digest
	}
	if revision == "" {
		revision = fmt.Sprintf("live-%d-%x", n, h.Sum(nil))
	} else if fmt.Sprintf("%x", h.Sum(nil)) != expected {
		return empty, sql.ErrNoRows
	}
	window, err := selectRunningWindow(source, budget, revision)
	if err != nil {
		return empty, err
	}
	window.Before += base
	window.EndOffset += base
	for k := range window.ContextToolOffsets {
		window.ContextToolOffsets[k] += base
	}
	return window, nil
}
