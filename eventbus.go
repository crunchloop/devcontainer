package devcontainer

import (
	"fmt"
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
//
// Sends to out never block, so a slow caller loses events. The bus
// counts them: a build's lost events go on its BuildCompletedEvent
// (Dropped), and the rest are owed to the caller in a WarnEvent
// (events.WarnCodeEventsDropped) sent ahead of the next event that
// fits, or by Close.
type eventBus struct {
	emitter *events.Emitter
	out     chan<- events.Event

	sendMu sync.Mutex // orders the drop report ahead of the event sent after it
	lost   int        // events dropped and not yet reported; guarded by sendMu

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
// caller channel (non-blocking; drops if full or out == nil). A drop
// is counted and reported by a later WarnEvent.
func (b *eventBus) Emit(ev events.Event) {
	if b == nil || b.out == nil {
		return
	}
	b.sendMu.Lock()
	defer b.sendMu.Unlock()
	if !b.sendLocked(ev) {
		b.lost++
	}
}

// listening reports whether the bus has a caller channel to send to.
func (b *eventBus) listening() bool {
	return b != nil && b.out != nil
}

// send stamps ev and sends it to out without blocking, first sending
// the report of earlier drops if one is owed and there is room for both.
// It reports whether ev was sent; a drop of ev is not counted here. On
// a bus that is not listening it sends nothing and reports true:
// nothing was lost.
func (b *eventBus) send(ev events.Event) bool {
	if !b.listening() {
		return true
	}
	b.sendMu.Lock()
	defer b.sendMu.Unlock()
	return b.sendLocked(ev)
}

func (b *eventBus) sendLocked(ev events.Event) bool {
	// The report goes first only if ev still fits after it: a report
	// must not push out the event behind it.
	if b.free() >= 2 {
		b.reportLostLocked()
	}
	stamped, ok := withStamp(ev, b.emitter.Stamp())
	if !ok {
		return true // not an event the bus surfaces: nothing was lost
	}
	return events.Send(b.out, stamped)
}

// addLost counts n dropped events. They are reported ahead of the next
// event that fits, or by Close.
func (b *eventBus) addLost(n int) {
	if n <= 0 || !b.listening() {
		return
	}
	b.sendMu.Lock()
	b.lost += n
	b.sendMu.Unlock()
}

// free is how many more events out can buffer. The bus sends under
// sendMu, so between the check and its sends free only grows, as the
// caller reads, unless something else sends to out too; then it is a
// hint, and an event it lets through to a full channel is still
// counted as dropped. An unbuffered out has no room to check: the
// report is then left to Close.
func (b *eventBus) free() int {
	return cap(b.out) - len(b.out)
}

// reportLostLocked sends the WarnEvent for the events lost so far, if
// any, and clears the count once it is sent. Caller holds sendMu.
func (b *eventBus) reportLostLocked() {
	if b.lost == 0 {
		return
	}
	noun := "events"
	if b.lost == 1 {
		noun = "event"
	}
	warn, _ := withStamp(events.WarnEvent{
		Code:    events.WarnCodeEventsDropped,
		Message: fmt.Sprintf("%d %s dropped: the events channel was full", b.lost, noun),
		Dropped: b.lost,
	}, b.emitter.Stamp())
	if events.Send(b.out, warn) {
		b.lost = 0
	}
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
		// Events of the current build lost on the way to the caller
		// (dropped by the runtime, reported in BuildEvent.Dropped, or
		// by the bus) and not yet reported.
		dropped int
	)
	// endBuild leaves the current build's unreported drops to the bus's
	// WarnEvent report: no BuildCompletedEvent of the build will.
	endBuild := func() {
		b.addLost(dropped)
		dropped = 0
	}
	defer endBuild()
	for be := range in {
		if be.Kind == buildSwitch {
			endBuild()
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
		dropped += be.Dropped
		ev := translateBuildEvent(be, cur.src, cur.start, feature)
		if done, ok := ev.(events.BuildCompletedEvent); ok {
			done.Dropped, dropped = dropped, 0
			if !b.send(done) {
				// Lost with the count it carried.
				b.addLost(done.Dropped + 1)
			}
			continue
		}
		if !b.send(ev) {
			dropped++
		}
	}
}

// Close flushes the build translator and stops accepting further events.
// It makes a last attempt to report events dropped and not yet
// reported. Safe to call from a defer.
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
	if b.out != nil {
		b.sendMu.Lock()
		b.reportLostLocked()
		b.sendMu.Unlock()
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
			Progress:   be.Progress,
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
