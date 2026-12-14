package remote

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"sync"

	"github.com/openvibely/openvibely/internal/models"
)

// BoardDelta describes Result.Values, which contains only new or changed rows.
// An empty Base means a complete snapshot in server order. IDs are owner-local.
type BoardDelta struct {
	Base      string         `json:"base,omitempty"`
	Version   string         `json:"version"`
	Revision  uint64         `json:"revision,omitempty"`
	Removed   []string       `json:"removed,omitempty"`
	Positions map[string]int `json:"positions,omitempty"`
}

type boardSnapshot struct {
	version string
	rows    []models.Task
}

// BoardSnapshots is private to one authenticated socket. Never share baselines
// across projects, consolidated scopes, sorts, or peers. Snapshots are immutable.
type BoardSnapshots struct {
	mu      sync.Mutex
	entries map[[32]byte]*boardSnapshot
	reading map[[32]byte]chan struct{}
}

func (r Read) isBoard() bool {
	return r.Page == nil && r.Store == "Tasks" && r.Method == "ListBoardByProjectWithCategorySorts"
}

func (r Read) boardKey() [32]byte {
	r.BoardBase = nil
	data, _ := json.Marshal(r)
	return sha256.Sum256(data)
}

// Serialize reads of the same view across browser windows. Each request then
// uses the previous reply's version, while unrelated views proceed independently.
func (b *BoardSnapshots) begin(ctx context.Context, key [32]byte) (func(), error) {
	for {
		b.mu.Lock()
		if done := b.reading[key]; done != nil {
			b.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-done:
				continue
			}
		}
		if b.reading == nil {
			b.reading = make(map[[32]byte]chan struct{})
		}
		done := make(chan struct{})
		b.reading[key] = done
		b.mu.Unlock()
		return func() {
			b.mu.Lock()
			delete(b.reading, key)
			close(done)
			b.mu.Unlock()
		}, nil
	}
}

func (b *BoardSnapshots) get(key [32]byte) *boardSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.entries[key]
}

func (b *BoardSnapshots) save(key [32]byte, previous, next *boardSnapshot) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Concurrent readers can finish out of order. A missed version simply
	// causes a fresh snapshot on the next read.
	if b.entries[key] != previous {
		return
	}
	if b.entries == nil {
		b.entries = make(map[[32]byte]*boardSnapshot)
	}
	if previous == nil && len(b.entries) >= 8 {
		for k := range b.entries {
			delete(b.entries, k)
			break
		}
	}
	b.entries[key] = next
}

func (b *BoardSnapshots) reply(read Read, rows []models.Task) Result {
	key := read.boardKey()
	prev := b.get(key)
	d := &BoardDelta{Version: rand.Text()}
	if len(rows) > 0 {
		d.Revision = rows[0].BoardRevision
	}
	changed := rows
	if prev != nil && prev.version == *read.BoardBase {
		d.Base = prev.version
		changed = nil
		old := make(map[string]int, len(prev.rows))
		for i, t := range prev.rows {
			old[t.ID] = i
		}
		// Surviving rows keep their relative order unless explicitly repositioned.
		// Inserting or removing a row doesn't transmit the IDs of all its neighbors.
		last := -1
		for i, t := range rows {
			j, found := old[t.ID]
			if !found || j < last {
				if d.Positions == nil {
					d.Positions = make(map[string]int)
				}
				d.Positions[t.ID] = i
			} else {
				last = j
			}
			if found {
				delete(old, t.ID)
				prior := prev.rows[j]
				prior.BoardRevision = t.BoardRevision
				if reflect.DeepEqual(prior, t) {
					continue
				}
			}
			changed = append(changed, t)
		}
		for id := range old {
			d.Removed = append(d.Removed, id)
		}
	}
	result := Result{BoardDelta: d}
	if len(changed) > 0 {
		data, err := Encode(changed)
		if err != nil {
			return Result{Error: err.Error()}
		}
		result.Values = data
	}
	b.save(key, prev, &boardSnapshot{d.Version, rows})
	return result
}

var errBoardDelta = errors.New("invalid remote task board delta")

func (d *BoardDelta) apply(prev *boardSnapshot, changed []models.Task) ([]models.Task, error) {
	if d.Version == "" {
		return nil, errBoardDelta
	}
	if d.Base == "" {
		return changed, nil
	}
	if prev == nil || prev.version != d.Base {
		return nil, errBoardDelta
	}
	byID := make(map[string]*models.Task, len(prev.rows))
	for i := range prev.rows {
		byID[prev.rows[i].ID] = &prev.rows[i]
	}
	for _, id := range d.Removed {
		delete(byID, id)
	}
	for i := range changed {
		byID[changed[i].ID] = &changed[i]
	}
	rows := make([]models.Task, len(byID))
	for id, i := range d.Positions {
		row, ok := byID[id]
		if !ok || id == "" || i < 0 || i >= len(rows) || rows[i].ID != "" {
			return nil, errBoardDelta
		}
		rows[i] = *row
		delete(byID, id)
	}
	i := 0
	for _, prior := range prev.rows {
		row, ok := byID[prior.ID]
		if !ok {
			continue
		}
		for i < len(rows) && rows[i].ID != "" {
			i++
		}
		if i >= len(rows) {
			return nil, errBoardDelta
		}
		rows[i] = *row
		i++
		delete(byID, row.ID)
	}
	if len(byID) > 0 {
		return nil, errBoardDelta
	}
	for i := range rows {
		rows[i].BoardRevision = d.Revision
	}
	return rows, nil
}

// Restore the usual store result before the router namespaces IDs in place.
func (b *BoardSnapshots) restore(key [32]byte, prev *boardSnapshot, result Result) (Result, error) {
	var changed []models.Task
	if len(result.Values) > 0 {
		if err := Decode(result.Values, &changed); err != nil {
			return Result{}, err
		}
	}
	rows, err := result.BoardDelta.apply(prev, changed)
	if err != nil {
		return Result{}, err
	}
	data, err := Encode(rows)
	if err != nil {
		return Result{}, err
	}
	b.save(key, prev, &boardSnapshot{result.BoardDelta.Version, rows})
	return Result{Values: data}, nil
}
