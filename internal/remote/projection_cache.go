package remote

import (
	"context"
	"reflect"
	"time"

	"github.com/openvibely/openvibely/internal/models"
)

// WithCachedProjections allows nonblocking reads of the remote project list.
func WithCachedProjections(ctx context.Context) context.Context {
	return context.WithValue(ctx, projectionContextKey{}, true)
}

type projectionContextKey struct{}

type projectionEntry struct {
	result     Result
	valid      bool
	refreshing bool
	failed     bool
	next       time.Time
	backoff    time.Duration
}

func cacheableProjection(read Read) bool {
	return read.Page == nil && read.Store == "Projects" && read.Method == "ListAPIProjects"
}

func (c *Conn) cachedProjection(read Read) (Result, error) {
	if c.ctx.Err() != nil {
		return Result{}, ErrUnavailable
	}
	c.mu.Lock()
	entry := &c.projectList
	now := time.Now()
	if c.ws != nil && !entry.refreshing && !now.Before(entry.next) && c.ctx.Err() == nil {
		entry.refreshing = true
		go c.refreshProjection(read, c.projectRevision)
	}
	result, valid := entry.result, entry.valid
	c.mu.Unlock()
	if !valid {
		return Result{}, ErrUnavailable
	}
	return result, nil
}

func (c *Conn) refreshProjection(read Read, projectRevision uint64) {
	ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
	defer cancel()
	result, err := c.Call(ctx, read)
	if err == nil {
		err = resultError(result)
	}
	c.mu.Lock()
	entry := &c.projectList
	entry.refreshing = false
	if c.projectRevision != projectRevision {
		// A live snapshot/delta received while the query was running is newer.
		entry.next = time.Time{}
		c.mu.Unlock()
		return
	}
	failed := err != nil && result.Code == "" && result.Error == ""
	changed := entry.failed != failed || (entry.valid && (result.Code != "" || result.Error != ""))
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
	if err == nil && c.hub.OnProjects != nil {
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
