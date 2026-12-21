package devcontainer

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/crunchloop/devcontainer/config"
	"github.com/crunchloop/devcontainer/events"
	"github.com/crunchloop/devcontainer/runtime"
)

// chunk is one write a streamed command makes.
type chunk struct {
	stream string // "stdout" or "stderr"
	data   string
}

// streamScript is what a streamed command writes, in order, and how it
// exits. after, when set, runs once the command has written everything.
type streamScript struct {
	chunks []chunk
	exit   int
	after  func()
}

// streamingRuntime is a scriptedRuntime whose matching commands write
// their output to the writers the exec was given, chunk by chunk, as a
// real runtime streams it.
type streamingRuntime struct {
	*scriptedRuntime
	mu      sync.Mutex
	streams map[string]streamScript
}

func newStreamingRuntime() *streamingRuntime {
	return &streamingRuntime{scriptedRuntime: newScriptedRuntime(), streams: map[string]streamScript{}}
}

func (s *streamingRuntime) ExecContainer(ctx context.Context, id string, opts runtime.ExecOptions) (runtime.ExecResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for fragment, sc := range s.streams {
		if !strings.Contains(strings.Join(opts.Cmd, " "), fragment) {
			continue
		}
		for _, c := range sc.chunks {
			w := opts.Stdout
			if c.stream == "stderr" {
				w = opts.Stderr
			}
			if w == nil {
				return runtime.ExecResult{}, fmt.Errorf("no %s writer for %q", c.stream, fragment)
			}
			if _, err := w.Write([]byte(c.data)); err != nil {
				return runtime.ExecResult{}, err
			}
		}
		if sc.after != nil {
			sc.after()
		}
		return runtime.ExecResult{ExitCode: sc.exit}, nil
	}
	return s.scriptedRuntime.ExecContainer(ctx, id, opts)
}

// outLine is the part of a LifecycleOutputEvent the tests compare.
type outLine struct {
	Phase, Name, Stream, Line string
}

func outLines(evs []events.Event) []outLine {
	var got []outLine
	for _, ev := range evs {
		if o, ok := ev.(events.LifecycleOutputEvent); ok {
			got = append(got, outLine{o.Phase, o.Name, o.Stream, o.Line})
		}
	}
	return got
}

// phaseEvents returns the lifecycle events of phase, in order.
func phaseEvents(evs []events.Event, phase string) []events.Event {
	var got []events.Event
	for _, ev := range evs {
		switch e := ev.(type) {
		case events.LifecycleStartEvent:
			if e.Phase == phase {
				got = append(got, e)
			}
		case events.LifecycleOutputEvent:
			if e.Phase == phase {
				got = append(got, e)
			}
		case events.LifecycleCompletedEvent:
			if e.Phase == phase {
				got = append(got, e)
			}
		}
	}
	return got
}

// assertFramed checks evs is a start event, output events and a
// completed event, in that order, and returns the completed event.
func assertFramed(t *testing.T, evs []events.Event) events.LifecycleCompletedEvent {
	t.Helper()
	if len(evs) < 2 {
		t.Fatalf("got %d lifecycle events, want start ... completed", len(evs))
	}
	if _, ok := evs[0].(events.LifecycleStartEvent); !ok {
		t.Errorf("first event %T, want LifecycleStartEvent", evs[0])
	}
	for _, ev := range evs[1 : len(evs)-1] {
		if _, ok := ev.(events.LifecycleOutputEvent); !ok {
			t.Errorf("event %T between start and completed, want LifecycleOutputEvent", ev)
		}
	}
	done, ok := evs[len(evs)-1].(events.LifecycleCompletedEvent)
	if !ok {
		t.Fatalf("last event %T, want LifecycleCompletedEvent", evs[len(evs)-1])
	}
	return done
}

func upWithEvents(t *testing.T, rt runtime.Runtime, hx HostExecutor, body string) ([]events.Event, error) {
	t.Helper()
	eng, err := New(EngineOptions{Runtime: rt, HostExecutor: hx})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ch := make(chan events.Event, 1024)
	_, err = eng.Up(context.Background(), UpOptions{
		LocalWorkspaceFolder: writeImageDevcontainer(t, body),
		RunInitializeCommand: hx != nil,
		Events:               ch,
	})
	close(ch)
	var evs []events.Event
	for ev := range ch {
		evs = append(evs, ev)
	}
	return evs, err
}

func TestLifecycleOutput_SuccessStreamsLines(t *testing.T) {
	rt := newStreamingRuntime()
	rt.streams["example-setup"] = streamScript{chunks: []chunk{
		{"stdout", "step one\nstep t"},
		{"stderr", "warning: synthetic\n"},
		{"stdout", "wo\r\n"},
		{"stdout", "10%\r50%\r100%\n\n"},
		{"stderr", "last words"},
		{"stdout", "no newline at end"},
	}}
	evs, err := upWithEvents(t, rt, nil, `{
		"image":"alpine:3.20",
		"postCreateCommand":"example-setup"
	}`)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	pc := phaseEvents(evs, "postCreate")
	done := assertFramed(t, pc)
	if done.ExitCode != 0 || done.Dropped != 0 {
		t.Errorf("completed: exit %d, dropped %d; want 0, 0", done.ExitCode, done.Dropped)
	}
	want := []outLine{
		{"postCreate", "", "stdout", "step one"},
		{"postCreate", "", "stderr", "warning: synthetic"},
		{"postCreate", "", "stdout", "step two"},
		{"postCreate", "", "stdout", "100%"},
		{"postCreate", "", "stdout", "no newline at end"},
		{"postCreate", "", "stderr", "last words"},
	}
	if got := outLines(pc); !reflect.DeepEqual(got, want) {
		t.Errorf("output lines:\n got %q\nwant %q", got, want)
	}
}

func TestLifecycleOutput_FailureStreamsLinesAndKeepsTail(t *testing.T) {
	rt := newStreamingRuntime()
	rt.streams["example-broken"] = streamScript{exit: 3, chunks: []chunk{
		{"stdout", "building\n"},
		{"stderr", "error: synthetic failure\n"},
		{"stdout", "giving up\n"},
	}}
	evs, err := upWithEvents(t, rt, nil, `{
		"image":"alpine:3.20",
		"onCreateCommand":"example-broken"
	}`)
	var le *LifecycleError
	if !errors.As(err, &le) {
		t.Fatalf("Up: want *LifecycleError, got %T: %v", err, err)
	}
	if le.ExitCode != 3 || le.Stdout != "building\ngiving up\n" || le.Stderr != "error: synthetic failure\n" {
		t.Errorf("LifecycleError = exit %d, stdout %q, stderr %q", le.ExitCode, le.Stdout, le.Stderr)
	}
	oc := phaseEvents(evs, "onCreate")
	if done := assertFramed(t, oc); done.ExitCode != 3 {
		t.Errorf("completed exit %d, want 3", done.ExitCode)
	}
	want := []outLine{
		{"onCreate", "", "stdout", "building"},
		{"onCreate", "", "stderr", "error: synthetic failure"},
		{"onCreate", "", "stdout", "giving up"},
	}
	if got := outLines(oc); !reflect.DeepEqual(got, want) {
		t.Errorf("output lines:\n got %q\nwant %q", got, want)
	}
}

func TestLifecycleOutput_ParallelCommandsKeepNames(t *testing.T) {
	rt := newStreamingRuntime()
	for _, name := range []string{"alpha", "beta"} {
		rt.streams["run-"+name] = streamScript{chunks: []chunk{
			{"stdout", name + " 1\n" + name + " "},
			{"stderr", name + " warn\n"},
			{"stdout", "2\n"},
		}}
	}
	evs, err := upWithEvents(t, rt, nil, `{
		"image":"alpine:3.20",
		"postStartCommand": {"alpha": "run-alpha", "beta": "run-beta"}
	}`)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	ps := phaseEvents(evs, "postStart")
	assertFramed(t, ps)
	if start := ps[0].(events.LifecycleStartEvent); start.Command != "alpha,beta" {
		t.Errorf("start Command = %q, want %q", start.Command, "alpha,beta")
	}
	byName := map[string][]outLine{}
	for _, l := range outLines(ps) {
		byName[l.Name] = append(byName[l.Name], l)
	}
	if len(byName) != 2 {
		t.Fatalf("output names %v, want alpha and beta", byName)
	}
	for _, name := range []string{"alpha", "beta"} {
		want := []outLine{
			{"postStart", name, "stdout", name + " 1"},
			{"postStart", name, "stderr", name + " warn"},
			{"postStart", name, "stdout", name + " 2"},
		}
		if got := byName[name]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s lines:\n got %q\nwant %q", name, got, want)
		}
	}
}

func TestRunLifecycleWithOptions_EmitsEvents(t *testing.T) {
	rt := newStreamingRuntime()
	rt.streams["example-create"] = streamScript{chunks: []chunk{{"stdout", "created\n"}}}
	eng, _ := New(EngineOptions{Runtime: rt})
	ws, err := eng.Up(context.Background(), UpOptions{
		LocalWorkspaceFolder: writeImageDevcontainer(t, `{
			"image":"alpine:3.20",
			"postCreateCommand":"example-create"
		}`),
		SkipLifecycle: true,
	})
	if err != nil {
		t.Fatalf("Up: %v", err)
	}

	ch := make(chan events.Event, 64)
	if err := eng.RunLifecycleWithOptions(context.Background(), ws, config.LifecyclePostCreate, RunLifecycleOptions{Events: ch}); err != nil {
		t.Fatalf("RunLifecycleWithOptions: %v", err)
	}
	evs := collect(ch)
	if len(evs) != 3 {
		t.Fatalf("got %d events (%v), want start, output, completed", len(evs), evs)
	}
	assertFramed(t, evs)
	if got, want := outLines(evs), []outLine{{"postCreate", "", "stdout", "created"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("output lines %q, want %q", got, want)
	}
	for i := 1; i < len(evs); i++ {
		if evs[i].Seq() <= evs[i-1].Seq() {
			t.Errorf("non-monotonic Seq: %d after %d", evs[i].Seq(), evs[i-1].Seq())
		}
	}
}

func TestLifecycleOutput_DroppedLinesCounted(t *testing.T) {
	const lines, room = 20, 5
	ch := make(chan events.Event, room)
	var received []events.Event
	var text strings.Builder
	for i := 0; i < lines; i++ {
		fmt.Fprintf(&text, "line %d\n", i)
	}
	rt := newStreamingRuntime()
	rt.streams["example-noisy"] = streamScript{
		chunks: []chunk{{"stdout", text.String()}},
		// The consumer catches up only once the command is done.
		after: func() { received = append(received, collect(ch)...) },
	}
	eng, _ := New(EngineOptions{Runtime: rt})
	ws, err := eng.Up(context.Background(), UpOptions{
		LocalWorkspaceFolder: writeImageDevcontainer(t, `{
			"image":"alpine:3.20",
			"postCreateCommand":"example-noisy"
		}`),
		SkipLifecycle: true,
	})
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if err := eng.RunLifecycleWithOptions(context.Background(), ws, config.LifecyclePostCreate, RunLifecycleOptions{Events: ch}); err != nil {
		t.Fatalf("RunLifecycleWithOptions: %v", err)
	}
	received = append(received, collect(ch)...)

	done := assertFramed(t, received)
	got := len(outLines(received))
	if got != room-1 { // the start event took one slot
		t.Errorf("received %d lines, want %d", got, room-1)
	}
	if done.Dropped != lines-got {
		t.Errorf("Dropped = %d, want %d", done.Dropped, lines-got)
	}
}

func TestEmitLifecycleCompleted_LostCompletionWarns(t *testing.T) {
	out := make(chan events.Event, 1)
	bus := newEventBus(events.NewEmitter(nil), out)
	bus.Emit(events.LifecycleStartEvent{Phase: "postCreate"}) // fills the channel
	emitLifecycleCompleted(bus, events.LifecycleCompletedEvent{Phase: "postCreate", Dropped: 2})
	<-out
	bus.Close()
	evs := collect(out)
	if len(evs) != 1 {
		t.Fatalf("got %v, want one WarnEvent", evs)
	}
	if w, ok := evs[0].(events.WarnEvent); !ok || w.Code != events.WarnCodeEventsDropped || w.Dropped != 3 {
		t.Errorf("got %+v, want a WarnEvent reporting 3 dropped (2 lines and the completion)", evs[0])
	}
}

func TestLifecycleOutput_ErrorTailIsBounded(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	long := strings.Repeat(line, 3*lifecycleTailBytes/len(line))
	rt := newStreamingRuntime()
	rt.streams["example-loud"] = streamScript{exit: 1, chunks: []chunk{
		{"stderr", "first line\n"},
		{"stderr", long},
		{"stderr", "final error"},
	}}
	_, err := upWithEvents(t, rt, nil, `{
		"image":"alpine:3.20",
		"postCreateCommand":"example-loud"
	}`)
	var le *LifecycleError
	if !errors.As(err, &le) {
		t.Fatalf("Up: want *LifecycleError, got %T: %v", err, err)
	}
	if len(le.Stderr) > lifecycleTailBytes {
		t.Errorf("Stderr is %d bytes, want at most %d", len(le.Stderr), lifecycleTailBytes)
	}
	if !strings.HasSuffix(le.Stderr, line+"final error") {
		t.Errorf("Stderr does not end with the last output: ...%q", le.Stderr[max(0, len(le.Stderr)-120):])
	}
	if !strings.HasPrefix(le.Stderr, line) {
		t.Errorf("Stderr does not start at a line start: %q...", le.Stderr[:min(len(le.Stderr), 120)])
	}
}

func TestTailBuffer(t *testing.T) {
	var tb tailBuffer
	tb.Write([]byte("short\n"))
	if got := tb.String(); got != "short\n" {
		t.Errorf("String() = %q, want the whole output", got)
	}

	// No line break near the cut: the tail starts at a rune start.
	tb = tailBuffer{}
	tb.Write([]byte(strings.Repeat("é", lifecycleTailBytes)))
	got := tb.String()
	if len(got) > lifecycleTailBytes || !strings.HasPrefix(got, "é") {
		t.Errorf("tail is %d bytes, starting %q; want at most %d, starting at a rune", len(got), got[:4], lifecycleTailBytes)
	}
}

// TestLifecycleOutput_CapturedOutputStillReported: a runtime that
// returns the output in ExecResult instead of writing it to the
// writers it was given still has it reported, and on the error.
func TestLifecycleOutput_CapturedOutputStillReported(t *testing.T) {
	rt := newScriptedRuntime()
	rt.scripts["example-captured"] = runtime.ExecResult{ExitCode: 2, Stdout: "out 1\nout 2\n", Stderr: "err 1"}
	evs, err := upWithEvents(t, rt, nil, `{
		"image":"alpine:3.20",
		"postCreateCommand":"example-captured"
	}`)
	var le *LifecycleError
	if !errors.As(err, &le) || le.Stdout != "out 1\nout 2\n" || le.Stderr != "err 1" {
		t.Fatalf("Up: got %v, want *LifecycleError carrying the output", err)
	}
	want := []outLine{
		{"postCreate", "", "stdout", "out 1"},
		{"postCreate", "", "stdout", "out 2"},
		{"postCreate", "", "stderr", "err 1"},
	}
	if got := outLines(phaseEvents(evs, "postCreate")); !reflect.DeepEqual(got, want) {
		t.Errorf("output lines:\n got %q\nwant %q", got, want)
	}
}

// outputHostExecutor returns canned output for each shell command.
type outputHostExecutor struct {
	out map[string]HostExecResult
}

func (o *outputHostExecutor) ExecHost(_ context.Context, cmd HostCommand) (HostExecResult, error) {
	return o.out[cmd.Shell], nil
}

func TestLifecycleOutput_InitializeCommand(t *testing.T) {
	hx := &outputHostExecutor{out: map[string]HostExecResult{
		"host-a": {Stdout: "a out\n", Stderr: "a err\n"},
		"host-b": {Stdout: "b out"},
	}}
	evs, err := upWithEvents(t, newScriptedRuntime(), hx, `{
		"image":"alpine:3.20",
		"initializeCommand": {"first": "host-a", "second": "host-b"}
	}`)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	init := phaseEvents(evs, "initialize")
	assertFramed(t, init)
	byName := map[string][]outLine{}
	for _, l := range outLines(init) {
		byName[l.Name] = append(byName[l.Name], l)
	}
	want := map[string][]outLine{
		"first": {
			{"initialize", "first", "stdout", "a out"},
			{"initialize", "first", "stderr", "a err"},
		},
		"second": {{"initialize", "second", "stdout", "b out"}},
	}
	if !reflect.DeepEqual(byName, want) {
		t.Errorf("output lines:\n got %q\nwant %q", byName, want)
	}
}

// TestCommandOutput_IgnoresWritesAfterFlush: output a runtime still
// writes after the exec returned (as on cancellation) sends nothing
// after the command's completion, which may be after the operation
// has returned and the caller has closed its channel.
func TestCommandOutput_IgnoresWritesAfterFlush(t *testing.T) {
	out := make(chan events.Event, 16)
	bus := newEventBus(events.NewEmitter(nil), out)
	co := newHookOutput(bus, "postCreate").command("")
	_, _ = co.Stdout().Write([]byte("before\npartial"))
	co.flush()
	_, _ = co.Stdout().Write([]byte(" more\nafter\n"))
	_, _ = co.Stderr().Write([]byte("late\n"))
	bus.Close()
	want := []outLine{
		{"postCreate", "", "stdout", "before"},
		{"postCreate", "", "stdout", "partial"},
	}
	if got := outLines(collect(out)); !reflect.DeepEqual(got, want) {
		t.Errorf("lines %q, want %q", got, want)
	}
	if stdout, stderr := co.tails(); stdout != "before\npartial" || stderr != "" {
		t.Errorf("tails %q, %q; want only what came before the flush", stdout, stderr)
	}
}
