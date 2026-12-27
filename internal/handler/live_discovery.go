package handler

import (
	"context"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// Only IDs and ordering metadata cross the discovery subscription. The ordinary
// execution subscription still authorizes and replays each output separately.
type executionDiscovery struct {
	Server  string                 `json:"server,omitempty"`
	Items   []models.LiveExecution `json:"items"`
	Removed []string               `json:"removed,omitempty"`
}

func (h *Handler) localRunningExecutions(ctx context.Context) ([]models.LiveExecution, error) {
	items, err := h.execRepo.ListLiveExecutions(ctx)
	if err != nil || h.projectAccessSvc == nil {
		return items, err
	}
	visible := items[:0]
	allowed := map[string]bool{}
	for _, item := range items {
		ok, checked := allowed[item.ProjectID]
		if !checked {
			ok = h.projectAccessSvc.Require(ctx, item.ProjectID, authz.View) == nil
			allowed[item.ProjectID] = ok
		}
		if ok {
			visible = append(visible, item)
		}
	}
	return visible, nil
}

// Listen before reading so a start racing with a snapshot queues another read.
// Each server has at most one read in flight and one pending refresh. A slow
// peer cannot hold up discovery on this machine or on another peer.
func (h *Handler) streamDiscovery(ctx context.Context, cmd liveCommand, send func(liveFrame) bool) {
	var tasks events.Subscriber
	var chats events.ChatSubscriber
	var missedTasks, missedChats <-chan struct{}
	var err error
	if h.broadcaster != nil {
		tasks, err = h.broadcaster.SubscribeExecutionChanges()
		if err != nil {
			send(liveFrame{Event: "retry"})
			return
		}
		defer h.broadcaster.Unsubscribe(tasks)
		missedTasks = h.broadcaster.Missed(tasks)
	}
	if h.chatBroadcaster != nil {
		chats, err = h.chatBroadcaster.SubscribeExecutionChanges()
		if err != nil {
			send(liveFrame{Event: "retry"})
			return
		}
		defer h.chatBroadcaster.Unsubscribe(chats)
		missedChats = h.chatBroadcaster.Missed(chats)
	}
	user := remote.SessionOwner(ctx)
	hub := h.remoteHub()

	servers, unwatch := h.remoteSessions.watch(user)
	defer unwatch()
	type source struct {
		conn  *remote.Conn
		dirty chan struct{}
		stop  context.CancelFunc
		known map[string]models.LiveExecution
	}
	type snapshot struct {
		server string
		owner  *source
		items  []models.LiveExecution
	}
	results := make(chan snapshot)
	sources := map[string]*source{}
	defer func() {
		for _, s := range sources {
			s.stop()
		}
	}()
	wake := func(server string) {
		if s := sources[server]; s != nil {
			select {
			case s.dirty <- struct{}{}:
			default:
			}
		}
	}
	add := func(server string, conn *remote.Conn) {
		child, stop := context.WithCancel(ctx)
		s := &source{conn: conn, dirty: make(chan struct{}, 1), stop: stop}
		sources[server] = s
		go func() {
			if conn != nil {
				defer hub.WatchExecutionChanges(user, server, s.dirty)()
			}
			var retry <-chan time.Time
			failures := 0
			for {
				select {
				case <-child.Done():
					return
				case <-s.dirty:
					failures = 0
				case <-retry:
				}
				retry = nil
				read, cancel := context.WithTimeout(child, 10*time.Second)
				var items []models.LiveExecution
				var err error
				if server == "" {
					items, err = h.localRunningExecutions(read)
				} else {
					items, err = h.execRepo.ListLiveExecutions(remote.WithServer(read, server))
				}
				cancel()
				if err != nil {
					if failures < 3 {
						retry = time.After(time.Second << failures)
						failures++
					}
					continue
				}
				select {
				case <-child.Done():
					return
				case results <- snapshot{server, s, items}:
				}
			}
		}()
		wake(server)
	}
	apply := func(server string, s *source, items []models.LiveExecution) bool {
		next := make(map[string]models.LiveExecution, len(items))
		delta := executionDiscovery{Server: server, Items: []models.LiveExecution{}}
		for _, item := range items {
			next[item.ID] = item
			if s.known[item.ID] != item {
				delta.Items = append(delta.Items, item)
			}
		}
		for id := range s.known {
			if _, ok := next[id]; !ok {
				delta.Removed = append(delta.Removed, id)
			}
		}
		initial := s.known == nil
		s.known = next
		if !initial && len(delta.Items) == 0 && len(delta.Removed) == 0 {
			return true
		}
		return send(liveFrame{Event: "running_executions", Data: delta})
	}
	reconcile := func(all bool) bool {
		for id, s := range sources {
			if id != "" && (hub.Get(user, id) != s.conn || !s.conn.Connected() || !h.remoteSignedIn(ctx, id)) {
				s.stop()
				delete(sources, id)
				if !apply(id, s, nil) {
					return false
				}
				continue
			}
			if all {
				wake(id)
			}
		}
		for _, id := range hub.Servers(user) {
			if sources[id] == nil && h.remoteSignedIn(ctx, id) {
				if conn := hub.Get(user, id); conn != nil {
					add(id, conn)
				}
			}
		}
		return true
	}
	if !send(liveFrame{Event: "subscribed"}) {
		return
	}
	add("", nil)
	if !reconcile(false) {
		return
	}
	invalidate := func(project, remoteUser string) {
		server, _ := remoteid.ServerOf(project)
		if server == "" && remoteUser == "" || server != "" && remoteUser == user {
			wake(server)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-servers:
			if !reconcile(false) {
				return
			}
		case <-cmd.changed:
			if !reconcile(true) {
				return
			}
		case <-missedTasks:
			if !reconcile(true) {
				return
			}
		case <-missedChats:
			if !reconcile(true) {
				return
			}
		case ev, ok := <-tasks:
			if !ok {
				return
			}
			invalidate(ev.ProjectID, ev.RemoteUserID)
		case ev, ok := <-chats:
			if !ok {
				return
			}
			invalidate(ev.ProjectID, ev.RemoteUserID)
		case r := <-results:
			if sources[r.server] != r.owner {
				continue
			}
			if r.server != "" && (hub.Get(user, r.server) != r.owner.conn || !h.remoteSignedIn(ctx, r.server)) {
				continue
			}
			if !apply(r.server, r.owner, r.items) {
				return
			}
		}
	}
}
