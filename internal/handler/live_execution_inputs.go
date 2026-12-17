package handler

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/web/templates/pages"
)

// Each socket owns its batches. Only execution subscriptions which passed
// admission join the batch, and each project has its own database read.
type executionInputReads struct {
	ctx     context.Context
	store   persistence.ChatInputRequestStore
	mu      sync.Mutex
	pending map[string]map[string][]chan executionInputs
}

type executionInputs struct {
	items []*events.ChatInputRequestEvent
	err   error
}

func (b *executionInputReads) read(project, exec string) <-chan executionInputs {
	if b == nil {
		return nil
	}
	reply := make(chan executionInputs, 1)
	b.mu.Lock()
	if b.pending == nil {
		b.pending = make(map[string]map[string][]chan executionInputs)
	}
	if b.pending[project] == nil {
		b.pending[project] = make(map[string][]chan executionInputs)
		time.AfterFunc(5*time.Millisecond, func() { b.flush(project) })
	}
	b.pending[project][exec] = append(b.pending[project][exec], reply)
	b.mu.Unlock()
	return reply
}

func (b *executionInputReads) flush(project string) {
	b.mu.Lock()
	batch := b.pending[project]
	delete(b.pending, project)
	b.mu.Unlock()
	ids := make([]string, 0, len(batch))
	for id := range batch {
		ids = append(ids, id)
	}
	ctx, cancel := context.WithTimeout(b.ctx, 5*time.Second)
	defer cancel()
	records, err := b.store.ListByExecutions(ctx, project, ids)
	results := make(map[string]executionInputs, len(ids))
	for _, record := range records {
		if record.ProjectID != project || batch[record.ExecutionID] == nil || record.Status != persistence.ChatInputRequestPending {
			continue
		}
		r := results[record.ExecutionID]
		req, decodeErr := chatInputRequestFromRecord(record)
		if decodeErr != nil {
			r.err = decodeErr
		} else if req.Installation != nil || time.Now().Before(req.ExpiresAt) {
			r.items = append(r.items, chatInputRequestForEvent(req))
		}
		results[record.ExecutionID] = r
	}
	for id, listeners := range batch {
		r := results[id]
		if err != nil {
			r.err = err
		}
		for _, ch := range listeners {
			ch <- r
		}
	}
}

// Use the same escaped cards as the page. For server-to-server subscriptions
// keep the payload structured until the relay has scoped the IDs locally.
func sendExecutionInputs(ctx context.Context, cmd liveCommand, items []*events.ChatInputRequestEvent, send func(liveFrame) bool) bool {
	if cmd.LocalOnly {
		if items == nil {
			items = []*events.ChatInputRequestEvent{}
		}
		return send(liveFrame{Event: "input_snapshot", Data: items})
	}
	var html strings.Builder
	if err := pages.ChatInputRequestCards(items).Render(ctx, &html); err != nil {
		return send(liveFrame{Event: "input_unavailable"})
	}
	return send(liveFrame{Event: "input_snapshot", Data: html.String()})
}

// Invalidate only after commit. Reading current state rather than replaying
// individual changes keeps a delayed creation from undoing a resolution.
func (h *Handler) executionInputsChanged(exec string) {
	h.executionStreamHub.Publish(events.ExecutionStreamEvent{ExecID: exec, Type: events.ExecutionStreamInputs})
}
