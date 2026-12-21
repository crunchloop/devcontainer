package devcontainer

import (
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
	}, src, time.Time{}, nil)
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
	got = translateBuildEvent(runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: "Step 1/2"}, src, time.Time{}, nil)
	if want := (events.BuildLogEvent{Source: src, Stream: "stdout", Line: "Step 1/2"}); got != want {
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
	}, src, time.Time{}, nil)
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
	got = translateBuildEvent(runtime.BuildEvent{Kind: runtime.BuildEventPullProgress, Message: "Downloading", LayerID: "abc"}, events.BuildSourceImage, time.Time{}, nil)
	if want := (events.BuildLayerEvent{Source: events.BuildSourceImage, LayerID: "abc", Status: "Downloading"}); got != want {
		t.Errorf("pull event = %+v, want %+v", got, want)
	}
}

// TestFeatureBuildChan_NamesFeatureSteps: in the feature build, log and
// layer events of a step that installs a feature carry the feature's ID;
// other steps' events, and a later build on the same bus, carry none.
func TestFeatureBuildChan_NamesFeatureSteps(t *testing.T) {
	out := make(chan events.Event, 32)
	bus := newEventBus(events.NewEmitter(nil), out)

	const (
		installStep = "[devcontainer_target 4/6] RUN cd /tmp/dc-features/0 && chmod +x ./run.sh && ./run.sh"
		otherStep   = "[devcontainer_target 2/6] RUN chmod -R 0755 /tmp/dc-features"
		feature     = "ghcr.io/example/features/tool:1"
	)
	stepFeature := func(name string) string {
		if name == installStep {
			return feature
		}
		return ""
	}

	ch := bus.FeatureBuildChan(stepFeature)
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventLayer, Message: "START " + installStep, LayerID: "sha256:inst", Vertex: "sha256:inst", VertexName: installStep}
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: "installing tool", Stream: "stdout", Vertex: "sha256:inst", VertexName: installStep}
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventLayer, Message: "DONE " + otherStep, LayerID: "sha256:other", Vertex: "sha256:other", VertexName: otherStep}
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: "no vertex"}
	seen := collectUntilCompleted(t, ch, out, "sha256:features")

	// A later build on the same bus maps no steps, even one named alike.
	ch = bus.BuildChan(events.BuildSourceDockerfile)
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: "same name", Vertex: "sha256:df", VertexName: installStep}
	bus.Close()
	close(out)
	for ev := range out {
		seen = append(seen, ev)
	}

	got := map[string]string{} // Line or Status -> Feature
	for _, ev := range seen {
		switch e := ev.(type) {
		case events.BuildLogEvent:
			got[e.Line] = e.Feature
		case events.BuildLayerEvent:
			got[e.Status] = e.Feature
		}
	}
	for key, want := range map[string]string{
		"START " + installStep: feature,
		"installing tool":      feature,
		"DONE " + otherStep:    "",
		"no vertex":            "",
		"same name":            "",
	} {
		f, ok := got[key]
		if !ok {
			t.Errorf("no event %q", key)
			continue
		}
		if f != want {
			t.Errorf("event %q: Feature = %q, want %q", key, f, want)
		}
	}
}

// collectUntilCompleted sends a completion with digest on ch and returns
// every event the bus emits up to it, so the build's events have all been
// translated before the next BuildChan call.
func collectUntilCompleted(t *testing.T, ch chan<- runtime.BuildEvent, out <-chan events.Event, digest string) []events.Event {
	t.Helper()
	ch <- runtime.BuildEvent{Kind: runtime.BuildEventCompleted, Digest: digest}
	var seen []events.Event
	deadline := time.After(time.Second)
	for {
		select {
		case ev := <-out:
			if e, ok := ev.(events.BuildCompletedEvent); ok && e.ImageID == digest {
				return seen
			}
			seen = append(seen, ev)
		case <-deadline:
			t.Fatalf("timed out waiting for BuildCompletedEvent %s", digest)
		}
	}
}
