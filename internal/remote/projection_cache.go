package remote

import (
	"context"
	"encoding/json"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/openvibely/openvibely/internal/models"
)

// WithCachedProjections opts UI-only projections into nonblocking reads. It must
// never be used for authorization, resource contents, or mutations.
func WithCachedProjections(ctx context.Context) (context.Context, *ProjectionStatus) {
	status := &ProjectionStatus{}
	return context.WithValue(ctx, projectionContextKey{}, status), status
}

type projectionContextKey struct{}
type ProjectionStatus struct{ stale atomic.Bool }

func (s *ProjectionStatus) Stale() bool { return s != nil && s.stale.Load() }

type projectionEntry struct {
	result     Result
	valid      bool
	refreshing bool
	failed     bool
	next       time.Time
	backoff    time.Duration
}

func cacheableProjection(read Read) bool {
	return read.Page == nil && (read.Store == "Projects" && read.Method == "ListAPIProjects" ||
		read.Store == "Executions" && read.Method == "ListLiveExecutions" ||
		read.Store == "Alerts" && read.Method == "CountUnread")
}

// ProjectionUnhealthy is separate from socket connectivity: a peer can answer
// WebSocket pings while its application stops answering reads.
func (c *Conn) ProjectionUnhealthy() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ws == nil || c.projectionFailed
}

// liveReadSucceeded restores availability without making old cached values
// fresh. Notify the UI only when this read actually clears an outage.
func (c *Conn) liveReadSucceeded() {
	c.mu.Lock()
	changed := c.projectionFailed
	c.projectionFailed = false
	c.mu.Unlock()
	if changed && c.hub != nil && c.hub.Get(c.userID, c.serverID) == c && c.hub.OnProjectionChange != nil {
		c.hub.OnProjectionChange(c.userID, c.serverID)
	}
}

func (c *Conn) cachedProjection(ctx context.Context, read Read, status *ProjectionStatus) (Result, error) {
	if c.ctx.Err() != nil {
		status.stale.Store(true)
		return Result{}, ErrUnavailable
	}
	encoded, err := json.Marshal(read)
	if err != nil {
		return Result{}, err
	}
	key := string(encoded)
	c.mu.Lock()
	if c.projections == nil {
		c.projections = make(map[string]*projectionEntry)
	}
	entry := c.projections[key]
	if entry == nil {
		// Bound scope-specific badge entries. Never evict an in-flight refresh.
		if len(c.projections) >= 128 {
			for k, candidate := range c.projections {
				if !candidate.refreshing {
					delete(c.projections, k)
					break
				}
			}
			if len(c.projections) >= 128 {
				c.mu.Unlock()
				status.stale.Store(true)
				return Result{}, ErrUnavailable
			}
		}
		entry = &projectionEntry{}
		c.projections[key] = entry
	}
	now := time.Now()
	stale := !entry.valid || entry.failed || c.ws == nil || now.After(entry.next)
	if stale {
		status.stale.Store(true)
	}
	if c.ws != nil && !entry.refreshing && !now.Before(entry.next) && c.ctx.Err() == nil {
		entry.refreshing = true
		go c.refreshProjection(key, read, entry)
	}
	result, valid := entry.result, entry.valid
	c.mu.Unlock()
	if !valid {
		return Result{}, ErrUnavailable
	}
	return result, nil
}

func (c *Conn) refreshProjection(key string, read Read, entry *projectionEntry) {
	ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
	defer cancel()
	c.mu.Lock()
	projectRevision := c.projectRevision
	c.mu.Unlock()
	// Publish background health and cache changes together below. Live Call
	// recovery must not notify listeners before this cache entry is updated.
	result, err := c.request(ctx, map[string]any{"op": "read", "read": read}, 60*time.Second)
	if err == nil {
		err = resultError(result)
	}
	c.mu.Lock()
	if c.projections[key] != entry {
		c.mu.Unlock()
		return
	}
	entry.refreshing = false
	if read.Store == "Projects" && c.projectRevision != projectRevision {
		// A live snapshot/delta received while the query was running is newer.
		entry.next = time.Time{}
		c.mu.Unlock()
		return
	}
	failed := err != nil && result.Code == "" && result.Error == ""
	changed := entry.failed != (err != nil) || c.projectionFailed != failed
	c.projectionFailed = failed
	if err != nil {
		entry.failed = result.Code == "" && result.Error == ""
		if entry.backoff == 0 {
			entry.backoff = 5 * time.Second
		} else {
			entry.backoff *= 2
		}
		if entry.backoff > 30*time.Second {
			entry.backoff = 30 * time.Second
		}
		entry.next = time.Now().Add(entry.backoff)
		// An explicit denial is not an outage: discard previously authorized data.
		if result.Code != "" || result.Error != "" {
			entry.valid = false
			entry.result = Result{}
		}
	} else {
		changed = changed || !entry.valid || string(entry.result.Values) != string(result.Values)
		entry.result, entry.valid, entry.failed, entry.backoff = result, true, false, 0
		entry.next = time.Now().Add(5 * time.Second)
	}
	c.mu.Unlock()
	if c.hub.Get(c.userID, c.serverID) != c {
		return
	}
	if changed && c.hub.OnProjectionChange != nil {
		c.hub.OnProjectionChange(c.userID, c.serverID)
	}
	if err == nil && read.Store == "Projects" && c.hub.OnProjects != nil {
		c.projectUpdates.Lock()
		defer c.projectUpdates.Unlock()
		c.mu.Lock()
		current := c.projectRevision == projectRevision
		c.mu.Unlock()
		if !current {
			return
		}
		values, decodeErr := decodeValues(result.Values, []reflect.Type{reflect.TypeOf([]models.ProjectAPIItem{})})
		if decodeErr == nil {
			projects := values[0].Interface().([]models.ProjectAPIItem)
			Tag(c.serverID, &projects)
			c.hub.OnProjects(c.userID, c.serverID, projects)
		}
	}
}
