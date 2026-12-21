package devcontainer

import (
	"fmt"
	"testing"

	"github.com/crunchloop/devcontainer/events"
	"github.com/crunchloop/devcontainer/runtime"
)

// steppedBuild starts a build whose translator waits for the test at
// every event: the stepFeature hook (called for each event with a
// VertexName, before the event is sent) signals reached and blocks on
// release. When the test receives from reached, every earlier event of
// the build has been sent or dropped, and the next send waits.
type steppedBuild struct {
	ch      chan<- runtime.BuildEvent
	reached chan struct{}
	release chan struct{}
}

func newSteppedBuild(bus *eventBus) *steppedBuild {
	s := &steppedBuild{reached: make(chan struct{}), release: make(chan struct{})}
	s.ch = bus.FeatureBuildChan(func(string) string {
		s.reached <- struct{}{}
		<-s.release
		return ""
	})
	return s
}

// line queues a log line. The bus channel is buffered, and the test
// queues fewer events than its capacity, so this does not block.
func (s *steppedBuild) line(text string) {
	s.ch <- runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: text, VertexName: "[1/1] RUN example"}
}

func (s *steppedBuild) completed(digest string) {
	s.ch <- runtime.BuildEvent{Kind: runtime.BuildEventCompleted, Digest: digest, VertexName: "[1/1] RUN example"}
}

// step lets the translator handle one queued event, running before
// first: when before runs, all earlier events have been sent or dropped.
func (s *steppedBuild) step(before func()) {
	<-s.reached
	if before != nil {
		before()
	}
	s.release <- struct{}{}
}

// collect drains out without blocking.
func collect(out chan events.Event) []events.Event {
	var got []events.Event
	for {
		select {
		case ev := <-out:
			got = append(got, ev)
		default:
			return got
		}
	}
}

type dropTally struct {
	lines     []string
	completed []events.BuildCompletedEvent
	warned    int // sum of WarnCodeEventsDropped Dropped
	warnings  int
}

func tally(evs []events.Event) dropTally {
	var d dropTally
	for _, ev := range evs {
		switch e := ev.(type) {
		case events.BuildLogEvent:
			d.lines = append(d.lines, e.Line)
		case events.BuildCompletedEvent:
			d.completed = append(d.completed, e)
		case events.WarnEvent:
			if e.Code == events.WarnCodeEventsDropped {
				d.warned += e.Dropped
				d.warnings++
			}
		}
	}
	return d
}

// TestBuildDrops_SlowSubscriber: a subscriber that falls behind gets a
// BuildCompletedEvent whose Dropped is exactly the lines it missed.
func TestBuildDrops_SlowSubscriber(t *testing.T) {
	const capacity, sent = 3, 10
	out := make(chan events.Event, capacity)
	bus := newEventBus(events.NewEmitter(nil), out)
	b := newSteppedBuild(bus)
	for i := range sent {
		b.line(fmt.Sprintf("line %d", i))
	}
	b.completed("sha256:slow")

	// The subscriber reads nothing while the lines arrive ...
	for range sent {
		b.step(nil)
	}
	// ... and catches up before the completion is sent.
	var got []events.Event
	b.step(func() { got = collect(out) })
	bus.Close()
	got = append(got, collect(out)...)

	d := tally(got)
	if len(d.lines) != capacity {
		t.Fatalf("received %d lines %q, want %d", len(d.lines), d.lines, capacity)
	}
	if len(d.completed) != 1 {
		t.Fatalf("BuildCompletedEvents = %d, want 1", len(d.completed))
	}
	missed := sent - len(d.lines)
	if d.completed[0].Dropped != missed {
		t.Errorf("Dropped = %d, want %d (lines missed)", d.completed[0].Dropped, missed)
	}
	if d.warnings != 0 {
		t.Errorf("drop warnings = %d, want none: the completion reported the drops", d.warnings)
	}
}

// TestBuildDrops_FastSubscriber: a subscriber that keeps up sees
// Dropped = 0 and no drop warning.
func TestBuildDrops_FastSubscriber(t *testing.T) {
	const sent = 10
	out := make(chan events.Event, 64)
	bus := newEventBus(events.NewEmitter(nil), out)
	ch := bus.BuildChan(events.BuildSourceDockerfile)
	for i := range sent {
		ch <- runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: fmt.Sprintf("line %d", i)}
	}
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventCompleted, Digest: "sha256:fast"}
	bus.Close()
	close(out)

	var evs []events.Event
	for ev := range out {
		evs = append(evs, ev)
	}
	d := tally(evs)
	if len(d.lines) != sent || len(d.completed) != 1 {
		t.Fatalf("received %d lines and %d completions, want %d and 1", len(d.lines), len(d.completed), sent)
	}
	if d.completed[0].Dropped != 0 {
		t.Errorf("Dropped = %d, want 0", d.completed[0].Dropped)
	}
	if d.warnings != 0 {
		t.Errorf("drop warnings = %d, want 0", d.warnings)
	}
}

// TestBuildDrops_RuntimeDropsCounted: drops the runtime reports in
// BuildEvent.Dropped add to the build's count.
func TestBuildDrops_RuntimeDropsCounted(t *testing.T) {
	out := make(chan events.Event, 16)
	bus := newEventBus(events.NewEmitter(nil), out)
	ch := bus.BuildChan(events.BuildSourceImage)
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventPullProgress, Message: "Downloading", Dropped: 4}
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventCompleted, Digest: "sha256:pull", Dropped: 2}
	bus.Close()
	close(out)

	var evs []events.Event
	for ev := range out {
		evs = append(evs, ev)
	}
	d := tally(evs)
	if len(d.completed) != 1 || d.completed[0].Dropped != 6 {
		t.Fatalf("completions = %+v, want one with Dropped 6", d.completed)
	}
	if d.warnings != 0 {
		t.Errorf("drop warnings = %d, want 0", d.warnings)
	}
}

// TestBuildDrops_NoCompletionWarns: a build that ends without a
// completion (it failed) reports its drops in a WarnEvent.
func TestBuildDrops_NoCompletionWarns(t *testing.T) {
	out := make(chan events.Event, 16)
	bus := newEventBus(events.NewEmitter(nil), out)
	ch := bus.BuildChan(events.BuildSourceDockerfile)
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: "error: example failure", Dropped: 3}
	bus.Close()
	close(out)

	var evs []events.Event
	for ev := range out {
		evs = append(evs, ev)
	}
	d := tally(evs)
	if d.warnings != 1 || d.warned != 3 {
		t.Errorf("drop warnings = %d reporting %d events, want 1 reporting 3", d.warnings, d.warned)
	}
	if last, ok := evs[len(evs)-1].(events.WarnEvent); !ok || last.Message != "3 events dropped: the events channel was full" {
		t.Errorf("last event = %+v, want the drop warning", evs[len(evs)-1])
	}
}

// TestBuildDrops_LostCompletionWarns: when the BuildCompletedEvent is
// dropped itself, its count and the completion are reported by a
// WarnEvent sent ahead of the next event that fits.
func TestBuildDrops_LostCompletionWarns(t *testing.T) {
	out := make(chan events.Event, 2)
	bus := newEventBus(events.NewEmitter(nil), out)
	b := newSteppedBuild(bus)
	b.line("first")
	b.line("second")
	b.line("third") // dropped: out is full
	b.completed("sha256:lost")
	b.line("after")

	b.step(nil) // first: delivered
	b.step(nil) // second: delivered
	b.step(nil) // third: dropped
	b.step(nil) // completion (Dropped 1): dropped
	var got []events.Event
	b.step(func() { got = collect(out) }) // room for the report and "after"
	bus.Close()
	got = append(got, collect(out)...)

	if len(got) != 4 {
		t.Fatalf("received %d events %+v, want 4", len(got), got)
	}
	w, ok := got[2].(events.WarnEvent)
	if !ok || w.Code != events.WarnCodeEventsDropped || w.Dropped != 2 {
		t.Errorf("event 2 = %+v, want a drop warning for 2 events (the line and the completion)", got[2])
	}
	if l, ok := got[3].(events.BuildLogEvent); !ok || l.Line != "after" {
		t.Errorf("event 3 = %+v, want line %q", got[3], "after")
	}
}

// TestDropReport_DoesNotPushOutNextEvent: with one free slot, an owed
// report waits and the event takes the slot, so a report never costs
// the caller the event behind it.
func TestDropReport_DoesNotPushOutNextEvent(t *testing.T) {
	out := make(chan events.Event, 2)
	bus := newEventBus(events.NewEmitter(nil), out)
	bus.Emit(events.ContainerCreatingEvent{})
	bus.Emit(events.ContainerCreatedEvent{ContainerID: "c1"})
	bus.Emit(events.ContainerStartedEvent{}) // dropped
	<-out                                    // one free slot
	ch := bus.BuildChan(events.BuildSourceImage)
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventCompleted, Digest: "sha256:kept"}
	bus.Close() // finds out full: the report stays owed

	got := collect(out)
	if len(got) != 2 {
		t.Fatalf("received %+v, want ContainerCreated and the completion", got)
	}
	if c, ok := got[1].(events.BuildCompletedEvent); !ok || c.ImageID != "sha256:kept" {
		t.Errorf("event 1 = %+v, want the BuildCompletedEvent", got[1])
	}
	if bus.lost != 1 {
		t.Errorf("owed drops = %d, want 1", bus.lost)
	}
}

// TestEmitDrops_ReportedAheadOfNextEvent: any event dropped by Emit is
// reported by a WarnEvent ahead of the next event that fits.
func TestEmitDrops_ReportedAheadOfNextEvent(t *testing.T) {
	out := make(chan events.Event, 2)
	bus := newEventBus(events.NewEmitter(nil), out)
	bus.Emit(events.ContainerCreatingEvent{})
	bus.Emit(events.ContainerCreatedEvent{ContainerID: "c1"})
	bus.Emit(events.ContainerStartedEvent{}) // dropped
	bus.Emit(events.LifecycleStartEvent{})   // dropped
	collect(out)
	bus.Emit(events.ContainerStoppedEvent{ContainerID: "c1"})
	got := collect(out)

	if len(got) != 2 {
		t.Fatalf("received %+v, want the drop warning and the event", got)
	}
	w, ok := got[0].(events.WarnEvent)
	if !ok || w.Dropped != 2 || w.Code != events.WarnCodeEventsDropped {
		t.Errorf("event 0 = %+v, want a drop warning for 2 events", got[0])
	}
	if _, ok := got[1].(events.ContainerStoppedEvent); !ok {
		t.Errorf("event 1 = %+v, want ContainerStoppedEvent", got[1])
	}
	if got[0].Seq() >= got[1].Seq() {
		t.Errorf("warning Seq %d not before event Seq %d", got[0].Seq(), got[1].Seq())
	}
	bus.Close()
	if len(collect(out)) != 0 {
		t.Error("Close sent a report with nothing owed")
	}
}
