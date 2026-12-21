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

	switchMu sync.Mutex // serializes buildChan and Close
	mu       sync.Mutex
	buildCh  chan runtime.BuildEvent // lazily started
	pending  []buildState            // builds started whose switch marker the translator hasn't read
	wg       sync.WaitGroup          // build translator goroutine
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
// runtime.BuildEvent into. The translator goroutine reads from it, maps
// each event to the events.Build* shape with the given source, and emits.
//
// The same channel is returned across calls — callers shouldn't close it
// themselves. Call Close at the end of the operation to drain.
//
// Each call starts a new build: its source, start time and step mapping
// apply to the events sent after the call. Events sent before it, still
// buffered, keep the previous build's, and every event is emitted in the
// order it was sent.
//
// If out is nil, or the bus is closed, returns nil — runtime methods
// skip the channel write.
func (b *eventBus) BuildChan(source events.BuildSource) chan<- runtime.BuildEvent {
	return b.buildChan(source, nil)
}

// FeatureBuildChan is BuildChan for the build that installs features.
// stepFeature maps a BuildKit step name to the ID of the feature the
// step installs ("" for other steps); its result fills Feature on the
// build's BuildLogEvents and BuildLayerEvents. The translator calls it
// for every event with a step name, so it must not block.
func (b *eventBus) FeatureBuildChan(stepFeature func(stepName string) string) chan<- runtime.BuildEvent {
	return b.buildChan(events.BuildSourceFeatures, stepFeature)
}

// buildState is what the translator attaches to one build's events.
type buildState struct {
	src         events.BuildSource
	start       time.Time           // stamped on BuildCompletedEvent as DurationMs
	stepFeature func(string) string // step name -> feature ID; nil but in the feature build
}

// buildSwitch is the Kind of the marker buildChan sends ahead of a new
// build's events: the translator takes the next pending buildState when
// it reads one. Runtimes never send it.
const buildSwitch runtime.BuildEventKind = "devcontainer.internal.build_switch"

func (b *eventBus) buildChan(source events.BuildSource, stepFeature func(string) string) chan<- runtime.BuildEvent {
	if b == nil || b.out == nil {
		return nil
	}
	// switchMu keeps pending in the order of the markers, and Close from
	// closing the channel under a marker's send.
	b.switchMu.Lock()
	defer b.switchMu.Unlock()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	if b.buildCh == nil {
		b.buildCh = make(chan runtime.BuildEvent, 64)
		b.wg.Add(1)
		go b.translateLoop(b.buildCh)
	}
	// Each build's DurationMs reflects its own wall-clock.
	b.pending = append(b.pending, buildState{src: source, start: time.Now(), stepFeature: stepFeature})
	ch := b.buildCh
	b.mu.Unlock()
	ch <- runtime.BuildEvent{Kind: buildSwitch}
	return ch
}

func (b *eventBus) translateLoop(in <-chan runtime.BuildEvent) {
	defer b.wg.Done()
	var (
		cur buildState
		// Feature of each install-step vertex of the current build seen
		// named, for its events that come without the name.
		vertexFeature map[string]string
	)
	for be := range in {
		if be.Kind == buildSwitch {
			b.mu.Lock()
			cur, b.pending = b.pending[0], b.pending[1:]
			b.mu.Unlock()
			vertexFeature = map[string]string{}
			continue
		}
		var feature string
		if cur.stepFeature != nil {
			if be.VertexName != "" {
				feature = cur.stepFeature(be.VertexName)
				if feature != "" && be.Vertex != "" {
					vertexFeature[be.Vertex] = feature
				}
			} else if be.Vertex != "" {
				feature = vertexFeature[be.Vertex]
			}
		}
		b.Emit(translateBuildEvent(be, cur.src, cur.start, feature))
	}
}

// Close flushes the build translator and stops accepting further events.
// Safe to call from a defer.
func (b *eventBus) Close() {
	if b == nil {
		return
	}
	b.switchMu.Lock()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		b.switchMu.Unlock()
		return
	}
	b.closed = true
	ch := b.buildCh
	b.mu.Unlock()
	b.switchMu.Unlock()
	if ch != nil {
		close(ch)
		b.wg.Wait()
	}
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
