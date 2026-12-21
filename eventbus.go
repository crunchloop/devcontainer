package devcontainer

import (
	"sync"
	"time"

	"github.com/crunchloop/devcontainer/events"
	"github.com/crunchloop/devcontainer/runtime"
)

// eventBus is the per-operation bridge between the caller's events.Event
// channel and the internal runtime.BuildEvent channel that runtime methods
// expect. It also stamps every emitted event with a fresh Seq/Time via the
// engine's Emitter.
//
// A nil bus is valid and silently discards all emissions and build events;
// callers don't need to nil-check before Emit / BuildChan.
type eventBus struct {
	emitter *events.Emitter
	out     chan<- events.Event

	mu       sync.Mutex
	buildChs []chan runtime.BuildEvent // one per BuildChan call, closed by Close
	wg       sync.WaitGroup            // build translator goroutines
	closed   bool
}

func newEventBus(emitter *events.Emitter, out chan<- events.Event) *eventBus {
	return &eventBus{emitter: emitter, out: out}
}

// Emit stamps ev's Base via the engine emitter and forwards it to the
// caller channel (non-blocking; drops if full or out == nil).
func (b *eventBus) Emit(ev events.Event) {
	if b == nil || b.out == nil {
		return
	}
	stamped, ok := withStamp(ev, b.emitter.Stamp())
	if !ok {
		return
	}
	events.Send(b.out, stamped)
}

// BuildChan returns a channel that runtime methods can write
// runtime.BuildEvent into for one build. A translator goroutine reads
// from it, maps each event to the events.Build* shape with the given
// source, and emits.
//
// Each call starts a new channel, so a build's source, start time and
// step mapping stay with its own events: a build's last events, still
// buffered when the next build starts, keep the build they came from.
// Events keep their order within a build; a build's last events may be
// emitted after the next build's first ones.
// Callers shouldn't close the channel themselves. Call Close at the end
// of the operation to drain.
//
// If out is nil, or the bus is closed, returns nil — runtime methods
// skip the channel write.
func (b *eventBus) BuildChan(source events.BuildSource) chan<- runtime.BuildEvent {
	return b.buildChan(source, nil)
}

// FeatureBuildChan is BuildChan for the build that installs features.
// stepFeature maps a BuildKit step name to the ID of the feature the
// step installs ("" for other steps); its result fills Feature on the
// build's BuildLogEvents and BuildLayerEvents.
func (b *eventBus) FeatureBuildChan(stepFeature func(stepName string) string) chan<- runtime.BuildEvent {
	return b.buildChan(events.BuildSourceFeatures, stepFeature)
}

func (b *eventBus) buildChan(source events.BuildSource, stepFeature func(string) string) chan<- runtime.BuildEvent {
	if b == nil || b.out == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	ch := make(chan runtime.BuildEvent, 64)
	b.buildChs = append(b.buildChs, ch)
	b.wg.Add(1)
	// Each build's DurationMs reflects its own wall-clock.
	go b.translateLoop(ch, source, time.Now(), stepFeature)
	return ch
}

func (b *eventBus) translateLoop(in <-chan runtime.BuildEvent, src events.BuildSource, start time.Time, stepFeature func(string) string) {
	defer b.wg.Done()
	// Feature of each install-step vertex seen named, for its events that
	// come without the name (a log line the decoder emitted before it knew
	// the vertex's name).
	vertexFeature := map[string]string{}
	for be := range in {
		var feature string
		if stepFeature != nil {
			if be.VertexName != "" {
				feature = stepFeature(be.VertexName)
				if feature != "" && be.Vertex != "" {
					vertexFeature[be.Vertex] = feature
				}
			} else if be.Vertex != "" {
				feature = vertexFeature[be.Vertex]
			}
		}
		b.Emit(translateBuildEvent(be, src, start, feature))
	}
}

// Close flushes the build translators and stops accepting further events.
// Safe to call from a defer.
func (b *eventBus) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	chs := b.buildChs
	b.buildChs = nil
	b.mu.Unlock()
	for _, ch := range chs {
		close(ch)
	}
	b.wg.Wait()
}

// translateBuildEvent maps a runtime.BuildEvent (which has no embedded
// Base) into the appropriate events.Build* type. The translator does not
// stamp Base; Emit handles that. feature is the ID of the feature the
// event's step installs, or "".
func translateBuildEvent(be runtime.BuildEvent, src events.BuildSource, start time.Time, feature string) events.Event {
	switch be.Kind {
	case runtime.BuildEventLayer, runtime.BuildEventPullProgress:
		return events.BuildLayerEvent{
			Source:     src,
			LayerID:    be.LayerID,
			Status:     be.Message,
			Vertex:     be.Vertex,
			VertexName: be.VertexName,
			Feature:    feature,
		}
	case runtime.BuildEventCompleted:
		var dur int64
		if !start.IsZero() {
			dur = time.Since(start).Milliseconds()
		}
		return events.BuildCompletedEvent{Source: src, ImageID: be.Digest, DurationMs: dur}
	default:
		stream := be.Stream
		if stream == "" {
			stream = "stdout"
		}
		return events.BuildLogEvent{
			Source:     src,
			Stream:     stream,
			Line:       be.Message,
			Vertex:     be.Vertex,
			VertexName: be.VertexName,
			Feature:    feature,
		}
	}
}

// withStamp clones ev with the given Base. Returns (ev, false) if ev's
// concrete type is not one of the known events package types. This is a
// switch rather than reflection to keep the hot path allocation-free and
// to enforce that every event type is intentionally surfaced through the
// bus.
func withStamp(ev events.Event, b events.Base) (events.Event, bool) {
	switch e := ev.(type) {
	case events.ConfigResolvedEvent:
		e.Base = b
		return e, true
	case events.ConfigWarningEvent:
		e.Base = b
		return e, true
	case events.FeatureResolveStartEvent:
		e.Base = b
		return e, true
	case events.FeatureResolvedEvent:
		e.Base = b
		return e, true
	case events.FeatureSkippedEvent:
		e.Base = b
		return e, true
	case events.BuildStartEvent:
		e.Base = b
		return e, true
	case events.BuildLogEvent:
		e.Base = b
		return e, true
	case events.BuildLayerEvent:
		e.Base = b
		return e, true
	case events.BuildCompletedEvent:
		e.Base = b
		return e, true
	case events.ContainerCreatingEvent:
		e.Base = b
		return e, true
	case events.ContainerCreatedEvent:
		e.Base = b
		return e, true
	case events.ContainerStartedEvent:
		e.Base = b
		return e, true
	case events.ContainerStoppedEvent:
		e.Base = b
		return e, true
	case events.ContainerRemovedEvent:
		e.Base = b
		return e, true
	case events.LifecycleStartEvent:
		e.Base = b
		return e, true
	case events.LifecycleOutputEvent:
		e.Base = b
		return e, true
	case events.LifecycleSkippedEvent:
		e.Base = b
		return e, true
	case events.LifecycleCompletedEvent:
		e.Base = b
		return e, true
	case events.ExecStartEvent:
		e.Base = b
		return e, true
	case events.ExecCompletedEvent:
		e.Base = b
		return e, true
	case events.WarnEvent:
		e.Base = b
		return e, true
	default:
		return ev, false
	}
}
