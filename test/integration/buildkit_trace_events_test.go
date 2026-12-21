//go:build integration

package integration

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	devcontainer "github.com/crunchloop/devcontainer"
	"github.com/crunchloop/devcontainer/events"
)

// TestBuildKit_PerVertexEventsEmitted asserts that BuildKit's
// per-vertex progress (moby.buildkit.trace aux records) is decoded and
// surfaced as BuildLayerEvent + BuildLogEvent for the dockerfile build.
//
// Regression guard for runtime/docker/buildkit_trace.go: if the aux
// decoder is removed or streamBuildOutput stops routing aux records to
// it, this test goes silent — zero dockerfile layer events and the RUN
// marker never appears in the log stream.
//
// The Dockerfile embeds a unique per-run marker in the RUN step so the
// build can't satisfy that vertex from cache; otherwise the test would
// still pass via "CACHED" layer events but the log assertion would
// flake based on prior runs.
func TestBuildKit_PerVertexEventsEmitted(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	eng, rt := newEngine(t)
	defer rt.Close()

	dir := t.TempDir()
	marker := fmt.Sprintf("BUILDKIT_TRACE_PROBE_%d", time.Now().UnixNano())
	mustWrite(t, filepath.Join(dir, "Dockerfile"), fmt.Sprintf(`
FROM alpine:3.20
RUN echo %s && echo %s_ERR >&2
`, marker, marker))
	mustWrite(t, filepath.Join(dir, ".devcontainer", "devcontainer.json"), `{
		"build": { "dockerfile": "../Dockerfile", "context": ".." }
	}`)

	evCh := make(chan events.Event, 1024)
	var (
		mu              sync.Mutex
		dockerfileLayer int
		dockerfileLogs  []string
		logEvents       []events.BuildLogEvent
		layerNames      = map[string]string{} // Vertex -> VertexName
	)
	consumerDone := make(chan struct{})
	go func() {
		defer close(consumerDone)
		for ev := range evCh {
			switch e := ev.(type) {
			case events.BuildLayerEvent:
				if e.Source == events.BuildSourceDockerfile {
					mu.Lock()
					dockerfileLayer++
					if e.Vertex != "" {
						layerNames[e.Vertex] = e.VertexName
					}
					mu.Unlock()
				}
			case events.BuildLogEvent:
				if e.Source == events.BuildSourceDockerfile {
					mu.Lock()
					dockerfileLogs = append(dockerfileLogs, e.Line)
					logEvents = append(logEvents, e)
					mu.Unlock()
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	wsObj, err := eng.Up(ctx, devcontainer.UpOptions{
		LocalWorkspaceFolder: dir,
		Recreate:             true,
		SkipLifecycle:        true,
		Events:               evCh,
	})
	// Per UpOptions.Events doc: close only after Up returns.
	close(evCh)
	<-consumerDone
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	defer func() { _ = eng.Down(context.Background(), wsObj, devcontainer.DownOptions{Remove: true}) }()

	mu.Lock()
	gotLayer := dockerfileLayer
	gotLogs := append([]string(nil), dockerfileLogs...)
	gotLogEvents := append([]events.BuildLogEvent(nil), logEvents...)
	mu.Unlock()

	// A 2-step BuildKit graph emits multiple vertex transitions (resolve
	// image config, FROM, internal load-build-context, RUN — start +
	// done per vertex). 2 is a conservative floor that proves the
	// decoder is firing at all.
	if gotLayer < 2 {
		t.Errorf("expected >=2 BuildLayerEvent from dockerfile build, got %d (aux decoder dead?)", gotLayer)
	}

	var sawMarker bool
	for _, line := range gotLogs {
		if strings.Contains(line, marker) {
			sawMarker = true
			break
		}
	}
	if !sawMarker {
		t.Errorf("RUN marker %q missing from %d log events (VertexLog decoder dead?): %v",
			marker, len(gotLogs), gotLogs)
	}

	// The RUN step's lines carry its vertex, which joins them to the
	// step's layer events, and its stderr line is tagged stderr.
	for _, tc := range []struct{ line, stream string }{
		{marker, "stdout"},
		{marker + "_ERR", "stderr"},
	} {
		var found *events.BuildLogEvent
		for i := range gotLogEvents {
			if gotLogEvents[i].Line == tc.line {
				found = &gotLogEvents[i]
				break
			}
		}
		if found == nil {
			t.Errorf("no whole log line %q", tc.line)
			continue
		}
		if found.Stream != tc.stream {
			t.Errorf("line %q: Stream = %q, want %q", tc.line, found.Stream, tc.stream)
		}
		if found.Vertex == "" || !strings.Contains(found.VertexName, "RUN echo") {
			t.Errorf("line %q: Vertex = %q, VertexName = %q, want the RUN step", tc.line, found.Vertex, found.VertexName)
		}
		if name, ok := layerNames[found.Vertex]; !ok || name != found.VertexName {
			t.Errorf("line %q: vertex %q has no matching BuildLayerEvent (got name %q)", tc.line, found.Vertex, name)
		}
	}
}

// TestBuildKit_FeatureStepEventsNameFeature asserts that the log and layer
// events of a feature's install step carry the feature's ID as written in
// devcontainer.json, and that the feature build's other steps carry none.
// The install script prints a per-run marker, so its step can't be
// satisfied from cache.
func TestBuildKit_FeatureStepEventsNameFeature(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	eng, rt := newEngine(t)
	defer rt.Close()

	const featureID = "./marker-feature"
	dir := t.TempDir()
	marker := fmt.Sprintf("FEATURE_STEP_PROBE_%d", time.Now().UnixNano())
	mustWrite(t, filepath.Join(dir, ".devcontainer", "devcontainer.json"), fmt.Sprintf(`{
		"image": %q,
		"features": { %q: {} }
	}`, testImage, featureID))
	featureDir := filepath.Join(dir, ".devcontainer", "marker-feature")
	mustWrite(t, filepath.Join(featureDir, "devcontainer-feature.json"), `{
		"id": "marker-feature",
		"version": "1.0.0"
	}`)
	mustWrite(t, filepath.Join(featureDir, "install.sh"), fmt.Sprintf("#!/bin/sh\nset -e\necho %s\n", marker))

	evCh := make(chan events.Event, 1024)
	var (
		mu     sync.Mutex
		logs   []events.BuildLogEvent
		layers []events.BuildLayerEvent
	)
	consumerDone := make(chan struct{})
	go func() {
		defer close(consumerDone)
		for ev := range evCh {
			mu.Lock()
			switch e := ev.(type) {
			case events.BuildLogEvent:
				if e.Source == events.BuildSourceFeatures {
					logs = append(logs, e)
				}
			case events.BuildLayerEvent:
				if e.Source == events.BuildSourceFeatures {
					layers = append(layers, e)
				}
			}
			mu.Unlock()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	wsObj, err := eng.Up(ctx, devcontainer.UpOptions{
		LocalWorkspaceFolder: dir,
		Recreate:             true,
		SkipLifecycle:        true,
		Events:               evCh,
	})
	close(evCh)
	<-consumerDone
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	defer func() { _ = eng.Down(context.Background(), wsObj, devcontainer.DownOptions{Remove: true}) }()

	var markerLine *events.BuildLogEvent
	for i := range logs {
		if logs[i].Line == marker {
			markerLine = &logs[i]
			break
		}
	}
	if markerLine == nil {
		t.Fatalf("install script output %q missing from %d feature build log events", marker, len(logs))
	}
	if markerLine.Feature != featureID {
		t.Errorf("install step log line: Feature = %q, want %q (VertexName %q)", markerLine.Feature, featureID, markerLine.VertexName)
	}

	var installLayers, otherLayers int
	for _, l := range layers {
		switch {
		case l.Vertex == markerLine.Vertex:
			installLayers++
			if l.Feature != featureID {
				t.Errorf("install step layer event %q: Feature = %q, want %q", l.Status, l.Feature, featureID)
			}
		case l.Vertex != "":
			otherLayers++
			if l.Feature != "" {
				t.Errorf("step %q: Feature = %q, want none", l.VertexName, l.Feature)
			}
		}
	}
	if installLayers == 0 || otherLayers == 0 {
		t.Errorf("feature build layer events: %d for the install step, %d for other steps; want both > 0", installLayers, otherLayers)
	}
}
