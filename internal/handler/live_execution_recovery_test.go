package handler

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

type replayCountingStore struct {
	persistence.ExecutionStore
	reads  int
	output string
	status models.ExecutionStatus
}

func (s *replayCountingStore) ReadOutputAfter(_ context.Context, _ string, offset int) (*persistence.ExecutionReplay, error) {
	s.reads++
	start := min(offset, len(s.output))
	return &persistence.ExecutionReplay{Output: s.output[start:], Start: start, Total: len(s.output), Status: s.status}, nil
}
func TestExecutionStreamNoPollingAndPersistedRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &replayCountingStore{status: models.ExecRunning}
		hub := events.NewExecutionStreamHub()
		h := &Handler{execRepo: store, executionStreamHub: hub}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		frames := make(chan liveFrame, 20)
		go h.streamExecution(ctx, liveCommand{ExecID: "exec"}, func(f liveFrame) bool { frames <- f; return true })
		synctest.Wait()
		require.Equal(t, 1, store.reads)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, 1, store.reads, "idle stream must not poll")
		hub.Publish(events.ExecutionStreamEvent{ExecID: "exec", Type: events.ExecutionStreamDelta, Delta: "hello", Offset: 5})
		synctest.Wait()
		require.Equal(t, "hello", (<-frames).Data)
		hub.Publish(events.ExecutionStreamEvent{ExecID: "exec", Type: events.ExecutionStreamPersisted, Offset: 5})
		synctest.Wait()
		require.Equal(t, 1, store.reads, "caught-up persistence signals must not read")
		// Persistence can catch up after reconnect, with no subsequent token.
		store.output = "hello missed"
		hub.Publish(events.ExecutionStreamEvent{ExecID: "exec", Type: events.ExecutionStreamPersisted, Offset: 12})
		synctest.Wait()
		require.Equal(t, " missed", (<-frames).Data)
		require.Equal(t, 2, store.reads)
		store.status = models.ExecCompleted
		hub.CloseTerminal("exec", models.ExecCompleted, "")
		synctest.Wait()
		require.Equal(t, "done", (<-frames).Event)
		require.Equal(t, 3, store.reads)
	})
}

// Seed the queue while the first replay frame is blocked on a slow consumer.
// Include overlap, multibyte text, a watermark, and a terminal frame.
func TestExecutionStreamBatchesQueuedRanges(t *testing.T) {
	hub := events.NewExecutionStreamHub()
	store := &replayCountingStore{status: models.ExecRunning, output: "abc"}
	h := &Handler{execRepo: store, executionStreamHub: hub}
	var frames []liveFrame
	h.streamExecution(t.Context(), liveCommand{ExecID: "exec", Offset: 1}, func(f liveFrame) bool {
		frames = append(frames, f)
		if len(frames) == 1 {
			publish := func(delta string, end int) {
				hub.Publish(events.ExecutionStreamEvent{ExecID: "exec", Type: events.ExecutionStreamDelta, Delta: delta, Offset: end})
			}
			publish("bcé", 5)
			publish("中", 8)
			hub.Publish(events.ExecutionStreamEvent{ExecID: "exec", Type: events.ExecutionStreamPersisted, Offset: 8})
			publish("!", 9)
			publish("!", 10)
			hub.CloseTerminal("exec", models.ExecCompleted, "")
		}
		return true
	})
	require.Equal(t, []liveFrame{
		{Event: "message", Data: "bc", Start: 1, Offset: 3},
		{Event: "message", Data: "é中", Start: 3, Offset: 8},
		{Event: "message", Data: "!!", Start: 8, Offset: 10},
		{Event: "done", Data: string(models.ExecCompleted), Offset: 10},
	}, frames)
	require.Equal(t, 2, store.reads)
}

func TestExecutionStreamBatchBoundaries(t *testing.T) {
	for _, next := range []events.ExecutionStreamEvent{
		{Type: events.ExecutionStreamDelta, Delta: "x", Offset: 4}, // gap
		{Type: events.ExecutionStreamDelta, Delta: "x", Offset: 2}, // duplicate
		{Type: events.ExecutionStreamDelta, Delta: strings.Repeat("x", 32767), Offset: 32769},
		{Type: events.ExecutionStreamInputs},
		{Type: events.ExecutionStreamError, Error: "failure"},
	} {
		sub := make(chan events.ExecutionStreamEvent, 2)
		sub <- events.ExecutionStreamEvent{Type: events.ExecutionStreamDelta, Delta: "b", Offset: 2}
		sub <- next
		ev := events.ExecutionStreamEvent{Type: events.ExecutionStreamDelta, Delta: "a", Offset: 1}
		pending, ok := batchExecutionDeltas(&ev, sub)
		require.True(t, ok)
		require.Equal(t, next, pending)
		require.Equal(t, "ab", ev.Delta)
		require.Equal(t, 2, ev.Offset)
	}
}

func TestExecutionStreamDropDuringBatchAndResume(t *testing.T) {
	hub := events.NewExecutionStreamHub()
	store := &replayCountingStore{status: models.ExecRunning, output: "a"}
	h := &Handler{execRepo: store, executionStreamHub: hub}
	messages := 0
	h.streamExecution(t.Context(), liveCommand{ExecID: "exec"}, func(f liveFrame) bool {
		messages++
		if messages == 1 {
			for i := range 100 {
				hub.Publish(events.ExecutionStreamEvent{ExecID: "exec", Type: events.ExecutionStreamDelta, Delta: "é", Offset: 1 + 2*(i+1)})
			}
			return true
		}
		require.Equal(t, 201, f.Offset)
		return false // connection dropped before delivery
	})
	require.Equal(t, 2, messages)
	require.Zero(t, hub.SubscriberCount())
	store.output += strings.Repeat("é", 100)
	store.status = models.ExecCompleted
	var frames []liveFrame
	h.streamExecution(t.Context(), liveCommand{ExecID: "exec", Offset: 1}, func(f liveFrame) bool { frames = append(frames, f); return true })
	require.Equal(t, []liveFrame{
		{Event: "message", Data: store.output[1:], Start: 1, Offset: 201},
		{Event: "done", Data: string(models.ExecCompleted), Offset: 201},
	}, frames)
}

type emptyExecutionInputStore struct {
	persistence.ChatInputRequestStore
}

func (emptyExecutionInputStore) ListByExecutions(context.Context, string, []string) ([]persistence.ChatInputRequestRecord, error) {
	return nil, nil
}

func TestExecutionStreamReadyInputsBetweenBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := events.NewExecutionStreamHub()
		store := &replayCountingStore{status: models.ExecRunning, output: "a"}
		h := &Handler{execRepo: store, executionStreamHub: hub}
		cmd := liveCommand{ExecID: "exec", LocalOnly: true, inputReads: &executionInputReads{ctx: t.Context(), store: emptyExecutionInputStore{}}}
		chunk := strings.Repeat("x", 20*1024)
		var order []string
		h.streamExecution(t.Context(), cmd, func(f liveFrame) bool {
			order = append(order, f.Event)
			if f.Event != "message" {
				return true
			}
			switch f.Offset {
			case 1:
				// Each pair exceeds the batch limit, keeping the next delta pending.
				for i := 1; i <= 3; i++ {
					hub.Publish(events.ExecutionStreamEvent{ExecID: "exec", Type: events.ExecutionStreamDelta, Delta: chunk, Offset: 1 + i*len(chunk)})
				}
				hub.CloseTerminal("exec", models.ExecCompleted, "")
			case 1 + len(chunk):
				// Let the input read complete while the first live send is blocked.
				time.Sleep(time.Second)
				synctest.Wait()
			}
			return true
		})
		require.Equal(t, []string{"message", "message", "input_snapshot", "message", "message", "done"}, order)
	})
}
