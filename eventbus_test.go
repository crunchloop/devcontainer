package devcontainer

import (
	"slices"
	"testing"
	"time"

	"github.com/crunchloop/devcontainer/events"
	"github.com/crunchloop/devcontainer/runtime"
)

// TestBuildCompletedEvent_DurationMs verifies that the bus stamps a real
// wall-clock duration on BuildCompletedEvent. Regression guard for the
// case where DurationMs was always 0 because the field was never set in
// translateBuildEvent.
func TestBuildCompletedEvent_DurationMs(t *testing.T) {
	out := make(chan events.Event, 16)
	bus := newEventBus(events.NewEmitter(nil), out)

	ch := bus.BuildChan(events.BuildSourceUIDReconcile)
	time.Sleep(20 * time.Millisecond)
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventCompleted, Digest: "sha256:abc"}
	bus.Close()
	close(out)

	var done *events.BuildCompletedEvent
	for ev := range out {
		if e, ok := ev.(events.BuildCompletedEvent); ok {
			done = &e
		}
	}
	if done == nil {
		t.Fatal("no BuildCompletedEvent emitted")
		return
	}
	if done.DurationMs < 15 {
		t.Errorf("DurationMs = %d, want >= 15 (slept 20ms before completion)", done.DurationMs)
	}
	if done.Source != events.BuildSourceUIDReconcile {
		t.Errorf("Source = %q, want %q", done.Source, events.BuildSourceUIDReconcile)
	}
}

// TestBuildCompletedEvent_DurationMs_ResetsPerSource verifies that
// successive BuildChan(source) calls on the same bus measure each build
// independently: the second build's duration is not inflated by the
// first build's elapsed time.
func TestBuildCompletedEvent_DurationMs_ResetsPerSource(t *testing.T) {
	out := make(chan events.Event, 32)
	bus := newEventBus(events.NewEmitter(nil), out)

	ch1 := bus.BuildChan(events.BuildSourceDockerfile)
	time.Sleep(50 * time.Millisecond)
	ch1 <- runtime.BuildEvent{Kind: runtime.BuildEventCompleted, Digest: "sha256:first"}

	// Drain so the translator has processed the first completion before
	// we reset the start timer for the second build.
	waitForCompleted(t, out, "sha256:first")

	bus.BuildChan(events.BuildSourceFeatures)
	time.Sleep(10 * time.Millisecond)
	ch1 <- runtime.BuildEvent{Kind: runtime.BuildEventCompleted, Digest: "sha256:second"}
	bus.Close()
	close(out)

	second := drainCompleted(out, "sha256:second")
	if second == nil {
		t.Fatal("no second BuildCompletedEvent emitted")
		return
	}
	if second.DurationMs >= 50 {
		t.Errorf("second DurationMs = %d, expected < 50 (start should have reset)", second.DurationMs)
	}
	if second.Source != events.BuildSourceFeatures {
		t.Errorf("second Source = %q, want %q", second.Source, events.BuildSourceFeatures)
	}
}

func waitForCompleted(t *testing.T, out chan events.Event, digest string) {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		select {
		case ev := <-out:
			if e, ok := ev.(events.BuildCompletedEvent); ok && e.ImageID == digest {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for BuildCompletedEvent %s", digest)
		}
	}
}

func drainCompleted(out chan events.Event, digest string) *events.BuildCompletedEvent {
	for ev := range out {
		if e, ok := ev.(events.BuildCompletedEvent); ok && e.ImageID == digest {
			return &e
		}
	}
	return nil
}

func TestTranslateBuildEvent_LogStreamAndVertex(t *testing.T) {
	src := events.BuildSourceDockerfile

	got := translateBuildEvent(runtime.BuildEvent{
		Kind:       runtime.BuildEventLog,
		Message:    "warning: example",
		Stream:     "stderr",
		Vertex:     "sha256:aaa",
		VertexName: "[1/1] RUN make",
	}, src, time.Time{}, "")
	want := events.BuildLogEvent{
		Source:     src,
		Stream:     "stderr",
		Line:       "warning: example",
		Vertex:     "sha256:aaa",
		VertexName: "[1/1] RUN make",
	}
	if got != want {
		t.Errorf("log event = %+v, want %+v", got, want)
	}

	// No stream (classic builder, compose, pulls): stdout, as before.
	got = translateBuildEvent(runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: "Step 1/2"}, src, time.Time{}, "")
	if want := (events.BuildLogEvent{Source: src, Stream: "stdout", Line: "Step 1/2"}); got != want {
		t.Errorf("log event = %+v, want %+v", got, want)
	}
}

func TestTranslateBuildEvent_LogProgress(t *testing.T) {
	src := events.BuildSourceFeatures
	line := "     0K .......... .......... 50% 1.00M 1s"
	got := translateBuildEvent(runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: line, Progress: true}, src, time.Time{}, "")
	if want := (events.BuildLogEvent{Source: src, Stream: "stdout", Line: line, Progress: true}); got != want {
		t.Errorf("log event = %+v, want %+v", got, want)
	}
}

func TestTranslateBuildEvent_LayerVertex(t *testing.T) {
	src := events.BuildSourceDockerfile

	got := translateBuildEvent(runtime.BuildEvent{
		Kind:       runtime.BuildEventLayer,
		Message:    "DONE [1/1] RUN make",
		LayerID:    "sha256:aaa",
		Vertex:     "sha256:aaa",
		VertexName: "[1/1] RUN make",
	}, src, time.Time{}, "")
	want := events.BuildLayerEvent{
		Source:     src,
		LayerID:    "sha256:aaa",
		Status:     "DONE [1/1] RUN make",
		Vertex:     "sha256:aaa",
		VertexName: "[1/1] RUN make",
	}
	if got != want {
		t.Errorf("layer event = %+v, want %+v", got, want)
	}

	// Pull progress carries no vertex.
	got = translateBuildEvent(runtime.BuildEvent{Kind: runtime.BuildEventPullProgress, Message: "Downloading", LayerID: "abc"}, events.BuildSourceImage, time.Time{}, "")
	if want := (events.BuildLayerEvent{Source: events.BuildSourceImage, LayerID: "abc", Status: "Downloading"}); got != want {
		t.Errorf("pull event = %+v, want %+v", got, want)
	}
}

// TestFeatureBuildChan_NamesFeatureSteps: in the feature build, log and
// layer events of a step that installs a feature carry the feature's ID;
// other steps' events, and a later build on the same bus, carry none.
// The feature build's events still buffered when the next build starts
// keep its source and feature, and all events stay in send order.
func TestFeatureBuildChan_NamesFeatureSteps(t *testing.T) {
	out := make(chan events.Event, 32)
	bus := newEventBus(events.NewEmitter(nil), out)

	const (
		installStep = "[devcontainer_target 4/6] RUN cd /tmp/dc-features/0 && chmod +x ./run.sh && ./run.sh"
		otherStep   = "[devcontainer_target 2/6] RUN chmod -R 0755 /tmp/dc-features"
		feature     = "ghcr.io/example/features/tool:1"
	)
	// The translator blocks in its first stepFeature call until release
	// is closed, so the feature build's events are still buffered when
	// the next build starts.
	release := make(chan struct{})
	stepFeature := func(name string) string {
		<-release
		if name == installStep {
			return feature
		}
		return ""
	}

	ch := bus.FeatureBuildChan(stepFeature)
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventLayer, Message: "START " + installStep, LayerID: "sha256:inst", Vertex: "sha256:inst", VertexName: installStep}
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: "installing tool", Stream: "stdout", Vertex: "sha256:inst", VertexName: installStep}
	// A line of the same vertex that came without its name.
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: "unnamed install line", Vertex: "sha256:inst"}
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventLayer, Message: "DONE " + otherStep, LayerID: "sha256:other", Vertex: "sha256:other", VertexName: otherStep}
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: "no vertex"}

	// A later build on the same bus maps no steps, even one named alike.
	df := bus.BuildChan(events.BuildSourceDockerfile)
	df <- runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: "same name", Vertex: "sha256:df", VertexName: installStep}
	close(release)
	bus.Close()
	close(out)

	type tag struct {
		source  events.BuildSource
		feature string
	}
	var order []string
	got := map[string]tag{} // Line or Status -> tag
	for ev := range out {
		switch e := ev.(type) {
		case events.BuildLogEvent:
			got[e.Line] = tag{e.Source, e.Feature}
			order = append(order, e.Line)
		case events.BuildLayerEvent:
			got[e.Status] = tag{e.Source, e.Feature}
			order = append(order, e.Status)
		}
	}
	fb := events.BuildSourceFeatures
	wantOrder := []string{"START " + installStep, "installing tool", "unnamed install line", "DONE " + otherStep, "no vertex", "same name"}
	for key, want := range map[string]tag{
		"START " + installStep: {fb, feature},
		"installing tool":      {fb, feature},
		"unnamed install line": {fb, feature},
		"DONE " + otherStep:    {fb, ""},
		"no vertex":            {fb, ""},
		"same name":            {events.BuildSourceDockerfile, ""},
	} {
		g, ok := got[key]
		if !ok {
			t.Errorf("no event %q", key)
			continue
		}
		if g != want {
			t.Errorf("event %q: Source, Feature = %q, %q; want %q, %q", key, g.source, g.feature, want.source, want.feature)
		}
	}
	if !slices.Equal(order, wantOrder) {
		t.Errorf("events emitted in order %q, want %q", order, wantOrder)
	}
}

// TestBuildChan_AfterClose: a closed bus hands out no channel, so a late
// build doesn't send on the closed one.
func TestBuildChan_AfterClose(t *testing.T) {
	out := make(chan events.Event, 4)
	bus := newEventBus(events.NewEmitter(nil), out)
	if bus.BuildChan(events.BuildSourceImage) == nil {
		t.Fatal("BuildChan = nil before Close")
	}
	bus.Close()
	if ch := bus.BuildChan(events.BuildSourceImage); ch != nil {
		t.Errorf("BuildChan after Close = %v, want nil", ch)
	}
}
