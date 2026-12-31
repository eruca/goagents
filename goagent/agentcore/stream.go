package agentcore

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/eruca/goagents/goagent/ports"
)

const runStreamBuffer = 64

type RunStream struct {
	Events      <-chan RunStreamEvent
	done        chan struct{}
	result      *RunResult
	err         error
	dropped     atomic.Uint64
	discard     chan struct{}
	discardOnce sync.Once
	relayDone   chan struct{}
}

// RunStreamEvent carries one of: a run Event, a ModelDelta of streamed model
// output, or, when Done is set, the run's Result and Error.
type RunStreamEvent struct {
	Event  Event
	Delta  *ModelDelta
	Result *RunResult
	Error  error
	Done   bool
}

// ModelDelta is a piece of model output streamed while a call runs, when the
// Agent's LLM implements ports.StreamingLLMClient: text, a piece of a tool
// call (see ports.ToolCallDelta), or both. Iteration identifies the model
// call. Deltas reach only the stream, never the Agent's EventSink. A streamed
// tool call is what the model asked for; whether it runs is decided after the
// call completes, by validation, policy, and approval.
type ModelDelta struct {
	Iteration int
	Content   string
	// Reasoning is a piece of the model's thinking, streamed apart from
	// Content.
	Reasoning string
	ToolCall  *ports.ToolCallDelta
}

// WithStreamQueueLimit caps the number of ordinary public events waiting in
// the relay. At capacity, new events (including deltas) are dropped until the
// consumer catches up. The terminal event, Wait result and configured sink are
// unaffected. A nonpositive limit preserves the default lossless FIFO queue.
func WithStreamQueueLimit(limit int) Option {
	return func(a *Agent) { a.streamQueueLimit = limit }
}

func (a *Agent) Stream(ctx context.Context, req RunRequest) *RunStream {
	events := make(chan RunStreamEvent)
	buffer := runStreamBuffer
	if a.streamQueueLimit > 0 {
		buffer = 0 // Only the bounded relay may hold queued events.
	}
	pending := make(chan RunStreamEvent, buffer)
	stream := &RunStream{
		Events:    events,
		done:      make(chan struct{}),
		discard:   make(chan struct{}),
		relayDone: make(chan struct{}),
	}
	sink := streamEventSink{
		events: pending,
		next:   a.eventSink,
	}

	go stream.relayRunStreamEvents(pending, events, a.streamQueueLimit)
	go func() {
		defer close(pending)
		onDelta := func(delta ModelDelta) {
			sendRunStreamEvent(pending, RunStreamEvent{Delta: &delta})
		}
		result, err := a.runWithEventSink(ctx, req, true, sink, onDelta)
		sendRunStreamEvent(pending, RunStreamEvent{Result: result, Error: err, Done: true})
	}()

	return stream
}

// Wait returns the same result and error to all callers. It is safe to
// call concurrently and does not require the public events to be drained.
func (s *RunStream) Wait() (*RunResult, error) {
	<-s.done
	return s.result, s.err
}

// DroppedEvents reports events lost to WithStreamQueueLimit. After Wait the
// count is final. Intentional discard via DiscardEvents is not counted.
func (s *RunStream) DroppedEvents() uint64 {
	return s.dropped.Load()
}

// DiscardEvents stops public event delivery without canceling the Agent run.
// Call it when Events will not be drained; repeated calls are safe.
func (s *RunStream) DiscardEvents() {
	s.discardOnce.Do(func() {
		close(s.discard)
	})
}

type streamEventSink struct {
	events chan<- RunStreamEvent
	next   EventSink
}

func (s streamEventSink) Emit(ctx context.Context, event Event) error {
	sendRunStreamEvent(s.events, RunStreamEvent{Event: event})
	if s.next != nil {
		_ = s.next.Emit(ctx, event)
	}
	return nil
}

func sendRunStreamEvent(events chan<- RunStreamEvent, event RunStreamEvent) {
	events <- event
}

// relayRunStreamEvents decouples execution from the public stream consumer.
// It preserves FIFO delivery while a consumer is active. After discard it
// clears queued events but keeps draining pending so the Agent cannot block.
func (s *RunStream) relayRunStreamEvents(pending <-chan RunStreamEvent, events chan<- RunStreamEvent, limit int) {
	defer close(s.relayDone)
	defer func() {
		if events != nil {
			close(events)
		}
	}()

	discard := s.discard
	queue := make([]RunStreamEvent, 0, runStreamBuffer)
	for pending != nil || len(queue) > 0 {
		var output chan<- RunStreamEvent
		var next RunStreamEvent
		if len(queue) > 0 {
			output = events
			next = queue[0]
		}

		select {
		case <-discard:
			queue = nil
			close(events)
			events, discard = nil, nil
		case event, ok := <-pending:
			if !ok {
				pending = nil
				continue
			}
			if event.Done {
				// All drops are accounted for before any waiter is released.
				s.result, s.err = event.Result, event.Error
				close(s.done)
			}
			if events == nil {
				continue
			}
			if !event.Done && limit > 0 && len(queue) >= limit {
				s.dropped.Add(1)
				continue
			}
			queue = append(queue, event)
		case output <- next:
			queue[0] = RunStreamEvent{}
			queue = queue[1:]
		}
	}
}
