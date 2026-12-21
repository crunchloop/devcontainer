package docker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/crunchloop/devcontainer/runtime"
)

// Wire-format helpers — build the minimal subset of StatusResponse we
// need to exercise the decoder, without depending on buildkit's
// generated Go types.

func appendString(buf []byte, fieldNum int, s string) []byte {
	buf = protowire.AppendTag(buf, protowire.Number(fieldNum), protowire.BytesType)
	return protowire.AppendString(buf, s)
}

func appendBool(buf []byte, fieldNum int, b bool) []byte {
	buf = protowire.AppendTag(buf, protowire.Number(fieldNum), protowire.VarintType)
	v := uint64(0)
	if b {
		v = 1
	}
	return protowire.AppendVarint(buf, v)
}

func appendSubmessage(buf []byte, fieldNum int, sub []byte) []byte {
	buf = protowire.AppendTag(buf, protowire.Number(fieldNum), protowire.BytesType)
	return protowire.AppendBytes(buf, sub)
}

// vertex builds a Vertex submessage payload.
func vertex(digest, name string, cached, started, completed bool, vErr string) []byte {
	var b []byte
	if digest != "" {
		b = appendString(b, 1, digest)
	}
	if name != "" {
		b = appendString(b, 3, name)
	}
	if cached {
		b = appendBool(b, 4, true)
	}
	if started {
		// Empty Timestamp submessage — presence is what we test for.
		b = appendSubmessage(b, 5, nil)
	}
	if completed {
		b = appendSubmessage(b, 6, nil)
	}
	if vErr != "" {
		b = appendString(b, 7, vErr)
	}
	return b
}

func vertexLog(vertex string, msg []byte) []byte {
	var b []byte
	if vertex != "" {
		b = appendString(b, 1, vertex)
	}
	if len(msg) > 0 {
		b = protowire.AppendTag(b, 4, protowire.BytesType)
		b = protowire.AppendBytes(b, msg)
	}
	return b
}

func statusResponse(vertexes [][]byte, logs [][]byte) []byte {
	var b []byte
	for _, v := range vertexes {
		b = appendSubmessage(b, 1, v)
	}
	for _, l := range logs {
		b = appendSubmessage(b, 3, l)
	}
	return b
}

// drain collects events from a channel until it's empty (non-blocking).
func drain(ch chan runtime.BuildEvent) []runtime.BuildEvent {
	var out []runtime.BuildEvent
	for {
		select {
		case e := <-ch:
			out = append(out, e)
		default:
			return out
		}
	}
}

func auxJSON(t *testing.T, payload []byte) json.RawMessage {
	t.Helper()
	b64 := base64.StdEncoding.EncodeToString(payload)
	raw, err := json.Marshal(b64)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestBuildkitTrace_VertexStartCompleteOnce(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)

	// First update: vertex appears in "started" state.
	d.handleAux(auxJSON(t, statusResponse(
		[][]byte{vertex("sha256:aaa", "[1/2] RUN echo hi", false, true, false, "")},
		nil,
	)), newBuildEventSender(ch))

	// Second update: same vertex, now also completed.
	d.handleAux(auxJSON(t, statusResponse(
		[][]byte{vertex("sha256:aaa", "[1/2] RUN echo hi", false, true, true, "")},
		nil,
	)), newBuildEventSender(ch))

	// Third update: same vertex again — should emit nothing.
	d.handleAux(auxJSON(t, statusResponse(
		[][]byte{vertex("sha256:aaa", "[1/2] RUN echo hi", false, true, true, "")},
		nil,
	)), newBuildEventSender(ch))

	got := drain(ch)
	if len(got) != 2 {
		t.Fatalf("event count = %d, want 2: %+v", len(got), got)
	}
	if got[0].Kind != runtime.BuildEventLayer || got[0].Message != "START [1/2] RUN echo hi" || got[0].LayerID != "sha256:aaa" {
		t.Errorf("start event = %+v", got[0])
	}
	if got[1].Kind != runtime.BuildEventLayer || got[1].Message != "DONE [1/2] RUN echo hi" {
		t.Errorf("done event = %+v", got[1])
	}
}

func TestBuildkitTrace_CachedAndError(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)

	d.handleAux(auxJSON(t, statusResponse(
		[][]byte{
			vertex("sha256:cached", "[cached] FROM alpine", true, true, true, ""),
			vertex("sha256:err", "[2/2] RUN false", false, true, true, "exit code 1"),
		},
		nil,
	)), newBuildEventSender(ch))

	got := drain(ch)
	if len(got) != 4 {
		t.Fatalf("event count = %d, want 4: %+v", len(got), got)
	}
	// Order within a single StatusResponse: start then complete per vertex,
	// vertexes in field-order. We assert by digest+kind, not strict order.
	byMsg := map[string]runtime.BuildEvent{}
	for _, e := range got {
		byMsg[e.Message] = e
	}
	if e, ok := byMsg["CACHED [cached] FROM alpine"]; !ok || e.LayerID != "sha256:cached" {
		t.Errorf("missing CACHED event: %+v", byMsg)
	}
	if e, ok := byMsg["ERROR: exit code 1 [2/2] RUN false"]; !ok || e.LayerID != "sha256:err" {
		t.Errorf("missing ERROR event: %+v", byMsg)
	}
}

func TestBuildkitTrace_LogSplitsLines(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)

	d.handleAux(auxJSON(t, statusResponse(
		nil,
		[][]byte{vertexLog("sha256:x", []byte("line one\nline two\n\nline three\n"))},
	)), newBuildEventSender(ch))

	got := drain(ch)
	if len(got) != 3 {
		t.Fatalf("event count = %d, want 3: %+v", len(got), got)
	}
	for i, want := range []string{"line one", "line two", "line three"} {
		if got[i].Kind != runtime.BuildEventLog || got[i].Message != want {
			t.Errorf("event[%d] = %+v, want log %q", i, got[i], want)
		}
	}
}

func TestBuildkitTrace_MalformedSilentlyIgnored(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 4)

	// Not valid base64.
	d.handleAux(json.RawMessage(`"!!!not-base64!!!"`), newBuildEventSender(ch))
	// Not a JSON string.
	d.handleAux(json.RawMessage(`{"oops":true}`), newBuildEventSender(ch))
	// Valid base64 but garbage protobuf — protowire's Consume returns
	// negative lengths and the decoder bails. No panic, no events.
	d.handleAux(auxJSON(t, []byte{0xff, 0xff, 0xff, 0xff}), newBuildEventSender(ch))

	if got := drain(ch); len(got) != 0 {
		t.Errorf("expected no events on malformed input, got %+v", got)
	}
}

func TestBuildkitTrace_UnknownFieldsSkipped(t *testing.T) {
	// Forward-compat: a StatusResponse with an unknown high-numbered
	// field type should be skipped without breaking known field decoding.
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 4)

	payload := statusResponse(
		[][]byte{vertex("sha256:fwd", "[fwd] step", false, true, true, "")},
		nil,
	)
	// Append an unknown varint field (field number 99).
	payload = protowire.AppendTag(payload, 99, protowire.VarintType)
	payload = protowire.AppendVarint(payload, 42)
	// And an unknown length-delimited field (100).
	payload = protowire.AppendTag(payload, 100, protowire.BytesType)
	payload = protowire.AppendString(payload, "future-field-value")

	d.handleAux(auxJSON(t, payload), newBuildEventSender(ch))

	got := drain(ch)
	if len(got) != 2 {
		t.Errorf("expected 2 events despite unknown fields, got %d: %+v", len(got), got)
	}
}

// vertexLogOn builds a VertexLog submessage payload with a stream
// number (1 = stdout, 2 = stderr).
func vertexLogOn(vertex string, stream int64, msg string) []byte {
	var b []byte
	if vertex != "" {
		b = appendString(b, 1, vertex)
	}
	b = protowire.AppendTag(b, 3, protowire.VarintType)
	b = protowire.AppendVarint(b, uint64(stream))
	b = protowire.AppendTag(b, 4, protowire.BytesType)
	return protowire.AppendBytes(b, []byte(msg))
}

// feed sends one StatusResponse through the decoder.
func feed(t *testing.T, d *buildkitTraceDecoder, ch chan runtime.BuildEvent, vertexes, logs [][]byte) {
	t.Helper()
	d.handleAux(auxJSON(t, statusResponse(vertexes, logs)), newBuildEventSender(ch))
}

// logLine is the part of a log BuildEvent the line-buffering tests
// compare.
type logLine struct {
	Vertex, VertexName, Stream, Line string
}

// logLines keeps the log events of evs, in order.
func logLines(evs []runtime.BuildEvent) []logLine {
	var out []logLine
	for _, e := range evs {
		if e.Kind == runtime.BuildEventLog {
			out = append(out, logLine{e.Vertex, e.VertexName, e.Stream, e.Message})
		}
	}
	return out
}

func assertLines(t *testing.T, got []runtime.BuildEvent, want []logLine) {
	t.Helper()
	gl := logLines(got)
	if len(gl) != len(want) {
		t.Fatalf("log lines = %d, want %d:\n got  %+v\n want %+v", len(gl), len(want), gl, want)
	}
	for i := range want {
		if gl[i] != want[i] {
			t.Errorf("line[%d] = %+v, want %+v", i, gl[i], want[i])
		}
	}
}

func TestBuildkitTrace_LayerEventsCarryVertex(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)
	feed(t, d, ch, [][]byte{vertex("sha256:aaa", "[1/2] RUN echo hi", false, true, true, "")}, nil)

	got := drain(ch)
	if len(got) != 2 {
		t.Fatalf("event count = %d, want 2: %+v", len(got), got)
	}
	for _, e := range got {
		if e.Vertex != "sha256:aaa" || e.VertexName != "[1/2] RUN echo hi" {
			t.Errorf("layer event %+v: want Vertex sha256:aaa and its name", e)
		}
	}
}

func TestBuildkitTrace_InterleavedVertices(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 64)
	const a, b = "sha256:aaa", "sha256:bbb"
	const an, bn = "[stage-a 2/2] RUN make", "[stage-b 2/2] RUN make"

	feed(t, d, ch, [][]byte{
		vertex(a, an, false, true, false, ""),
		vertex(b, bn, false, true, false, ""),
	}, nil)
	// Both stages write at once; each chunk ends mid-line.
	feed(t, d, ch, nil, [][]byte{
		vertexLogOn(a, 1, "a: compiling one\na: comp"),
		vertexLogOn(b, 1, "b: compiling one\nb: comp"),
	})
	feed(t, d, ch, nil, [][]byte{
		vertexLogOn(b, 1, "iling two\n"),
		vertexLogOn(a, 1, "iling two\n"),
	})

	assertLines(t, drain(ch), []logLine{
		{a, an, "stdout", "a: compiling one"},
		{b, bn, "stdout", "b: compiling one"},
		{b, bn, "stdout", "b: compiling two"},
		{a, an, "stdout", "a: compiling two"},
	})
}

func TestBuildkitTrace_LineSplitAcrossChunks(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)
	const v, vn = "sha256:aaa", "[1/1] RUN find /tmp/example"

	feed(t, d, ch, [][]byte{vertex(v, vn, false, true, false, "")}, nil)
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, "first line\nfind: '/tmp/example/*'")})
	if got := logLines(drain(ch)); len(got) != 1 || got[0].Line != "first line" {
		t.Fatalf("after first chunk got %+v, want only the whole first line", got)
	}
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, ": No such file or directory\n")})

	assertLines(t, drain(ch), []logLine{
		{v, vn, "stdout", "find: '/tmp/example/*': No such file or directory"},
	})
}

func TestBuildkitTrace_Stderr(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)
	const v, vn = "sha256:aaa", "[1/1] RUN ./configure"

	feed(t, d, ch, [][]byte{vertex(v, vn, false, true, false, "")}, nil)
	// stdout and stderr of one vertex each end mid-line; their tails
	// must not join.
	feed(t, d, ch, nil, [][]byte{
		vertexLogOn(v, 1, "checking for cc... "),
		vertexLogOn(v, 2, "warning: no "),
	})
	feed(t, d, ch, nil, [][]byte{
		vertexLogOn(v, 2, "config cache\nerror: stopping\n"),
		vertexLogOn(v, 1, "yes\n"),
	})

	assertLines(t, drain(ch), []logLine{
		{v, vn, "stderr", "warning: no config cache"},
		{v, vn, "stderr", "error: stopping"},
		{v, vn, "stdout", "checking for cc... yes"},
	})
}

func TestBuildkitTrace_TailFlushedAtVertexCompletion(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)
	const v, vn = "sha256:aaa", "[1/1] RUN printf done"

	feed(t, d, ch, [][]byte{vertex(v, vn, false, true, false, "")}, nil)
	feed(t, d, ch, nil, [][]byte{
		vertexLogOn(v, 1, "out tail"),
		vertexLogOn(v, 2, "err tail"),
	})
	if got := logLines(drain(ch)); len(got) != 0 {
		t.Fatalf("unterminated tails emitted before completion: %+v", got)
	}
	feed(t, d, ch, [][]byte{vertex(v, vn, false, true, true, "")}, nil)

	got := drain(ch)
	if len(got) != 3 {
		t.Fatalf("event count = %d, want 3: %+v", len(got), got)
	}
	assertLines(t, got[:2], []logLine{
		{v, vn, "stdout", "out tail"},
		{v, vn, "stderr", "err tail"},
	})
	if got[2].Kind != runtime.BuildEventLayer || got[2].Message != "DONE "+vn {
		t.Errorf("last event = %+v, want DONE after the flushed tails", got[2])
	}
}

func TestBuildkitTrace_CompletionInSameResponseAsLastOutput(t *testing.T) {
	// One StatusResponse carries a vertex's start, its output and its
	// completion. Lines come between START and DONE, and the tail is
	// not held back.
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)
	const v, vn = "sha256:aaa", "[1/1] RUN true"

	feed(t, d, ch,
		[][]byte{vertex(v, vn, false, true, true, "")},
		[][]byte{vertexLogOn(v, 1, "one\ntwo")},
	)
	got := drain(ch)
	var kinds []string
	for _, e := range got {
		kinds = append(kinds, string(e.Kind)+":"+e.Message)
	}
	want := []string{"layer:START " + vn, "log:one", "log:two", "layer:DONE " + vn}
	if len(kinds) != len(want) {
		t.Fatalf("events = %q, want %q", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Errorf("event[%d] = %q, want %q", i, kinds[i], want[i])
		}
	}

	// Output that arrives after completion is emitted at once.
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, "late")})
	assertLines(t, drain(ch), []logLine{{v, vn, "stdout", "late"}})
}

func TestBuildkitTrace_OverLimitLine(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)
	const v, vn = "sha256:aaa", "[1/1] RUN cat big"

	feed(t, d, ch, [][]byte{vertex(v, vn, false, true, false, "")}, nil)

	// An unterminated line grows past the limit over two chunks: the
	// first maxLogLineBytes go out as soon as the limit is passed.
	first := strings.Repeat("a", maxLogLineBytes-10)
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, first)})
	if got := logLines(drain(ch)); len(got) != 0 {
		t.Fatalf("line under the limit emitted early: %d lines", len(got))
	}
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, strings.Repeat("b", 30))})
	assertLines(t, drain(ch), []logLine{
		{v, vn, "stdout", first + strings.Repeat("b", 10)},
	})
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, "\n")})
	assertLines(t, drain(ch), []logLine{{v, vn, "stdout", strings.Repeat("b", 20)}})

	// A terminated line longer than the limit, in one chunk, is split
	// too.
	long := strings.Repeat("c", 2*maxLogLineBytes+5)
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, long+"\n")})
	assertLines(t, drain(ch), []logLine{
		{v, vn, "stdout", long[:maxLogLineBytes]},
		{v, vn, "stdout", long[maxLogLineBytes : 2*maxLogLineBytes]},
		{v, vn, "stdout", long[2*maxLogLineBytes:]},
	})
}

func TestBuildkitTrace_OverLimitLineSplitsOnRuneBoundary(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)
	const v = "sha256:aaa"

	// A 3-byte rune straddles the limit.
	line := strings.Repeat("x", maxLogLineBytes-1) + "€" + "tail"
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, line+"\n")})
	got := logLines(drain(ch))
	if len(got) != 2 {
		t.Fatalf("lines = %d, want 2", len(got))
	}
	if got[0].Line != strings.Repeat("x", maxLogLineBytes-1) || got[1].Line != "€tail" {
		t.Errorf("split at %d/%d bytes, want before the rune", len(got[0].Line), len(got[1].Line))
	}
	for i, l := range got {
		if !utf8.ValidString(l.Line) {
			t.Errorf("line[%d] is not valid UTF-8", i)
		}
	}
}

func TestBuildkitTrace_OpenBufferCap(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 4*maxOpenLineBuffers)

	digest := func(i int) string { return fmt.Sprintf("sha256:%04d", i) }
	for i := 0; i < maxOpenLineBuffers; i++ {
		feed(t, d, ch, nil, [][]byte{vertexLogOn(digest(i), 1, fmt.Sprintf("partial %d", i))})
	}
	if got := logLines(drain(ch)); len(got) != 0 {
		t.Fatalf("tails emitted below the cap: %+v", got)
	}
	// Writing to vertex 0 again makes vertex 1 the least recently
	// written; opening one more buffer flushes it.
	feed(t, d, ch, nil, [][]byte{vertexLogOn(digest(0), 1, " more")})
	feed(t, d, ch, nil, [][]byte{vertexLogOn(digest(maxOpenLineBuffers), 1, "one too many")})

	assertLines(t, drain(ch), []logLine{{digest(1), "", "stdout", "partial 1"}})
	if len(d.partial) != maxOpenLineBuffers {
		t.Errorf("open buffers = %d, want %d", len(d.partial), maxOpenLineBuffers)
	}

	d.flush(newBuildEventSender(ch))
	got := logLines(drain(ch))
	if len(got) != maxOpenLineBuffers {
		t.Fatalf("flushed lines = %d, want %d", len(got), maxOpenLineBuffers)
	}
	// Oldest write first: vertex 2 … then vertex 0, then the newest.
	if got[0].Line != "partial 2" || got[len(got)-2].Line != "partial 0 more" || got[len(got)-1].Line != "one too many" {
		t.Errorf("flush order: first %q, last two %q %q", got[0].Line, got[len(got)-2].Line, got[len(got)-1].Line)
	}
	if len(d.partial) != 0 {
		t.Errorf("open buffers after flush = %d, want 0", len(d.partial))
	}
}

// buildStream renders a docker build JSON-line response from objects.
func buildStream(t *testing.T, msgs ...any) io.ReadCloser {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, m := range msgs {
		if err := enc.Encode(m); err != nil {
			t.Fatal(err)
		}
	}
	return io.NopCloser(&b)
}

func traceMsg(payload []byte) map[string]any {
	return map[string]any{"id": "moby.buildkit.trace", "aux": base64.StdEncoding.EncodeToString(payload)}
}

func TestStreamBuildOutput_FlushesTailAtEndOfBuild(t *testing.T) {
	const v, vn = "sha256:aaa", "[1/1] RUN printf partial"
	body := buildStream(t,
		traceMsg(statusResponse([][]byte{vertex(v, vn, false, true, false, "")}, nil)),
		traceMsg(statusResponse(nil, [][]byte{vertexLogOn(v, 2, "line\nno newline")})),
	)
	ch := make(chan runtime.BuildEvent, 16)
	if err := streamBuildOutput(context.Background(), body, newBuildEventSender(ch)); err != nil {
		t.Fatal(err)
	}
	assertLines(t, drain(ch), []logLine{
		{v, vn, "stderr", "line"},
		{v, vn, "stderr", "no newline"},
	})
}

func TestStreamBuildOutput_FlushesTailOnBuildError(t *testing.T) {
	const v, vn = "sha256:aaa", "[1/1] RUN false"
	body := buildStream(t,
		traceMsg(statusResponse([][]byte{vertex(v, vn, false, true, false, "")}, nil)),
		traceMsg(statusResponse(nil, [][]byte{vertexLogOn(v, 2, "fatal: example failure")})),
		map[string]any{"errorDetail": map[string]any{"message": "exit code 1"}, "error": "exit code 1"},
	)
	ch := make(chan runtime.BuildEvent, 16)
	if err := streamBuildOutput(context.Background(), body, newBuildEventSender(ch)); err == nil {
		t.Fatal("want build error")
	}
	assertLines(t, drain(ch), []logLine{{v, vn, "stderr", "fatal: example failure"}})
}

func TestStreamBuildOutput_ClassicBuilderUnchanged(t *testing.T) {
	// Classic builder output carries no vertex or stream: events keep
	// those fields empty, as before.
	body := buildStream(t,
		map[string]any{"stream": "Step 1/2 : FROM example\n"},
		map[string]any{"status": "Pulling fs layer", "id": "abc123"},
	)
	ch := make(chan runtime.BuildEvent, 16)
	if err := streamBuildOutput(context.Background(), body, newBuildEventSender(ch)); err != nil {
		t.Fatal(err)
	}
	got := drain(ch)
	want := []runtime.BuildEvent{
		{Kind: runtime.BuildEventLog, Message: "Step 1/2 : FROM example"},
		{Kind: runtime.BuildEventLayer, Message: "Pulling fs layer"},
	}
	if len(got) != len(want) {
		t.Fatalf("events = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestBuildEventSender_CountsDrops: events that find the channel full
// are dropped and counted, and the count rides on the next event
// delivered.
func TestBuildEventSender_CountsDrops(t *testing.T) {
	ch := make(chan runtime.BuildEvent, 2)
	out := newBuildEventSender(ch)
	for i := range 5 {
		out.send(runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: fmt.Sprintf("line %d", i)})
	}
	got := drain(ch)
	if len(got) != 2 || got[0].Dropped != 0 || got[1].Dropped != 0 {
		t.Fatalf("first events = %+v, want 2 with Dropped 0", got)
	}
	out.send(runtime.BuildEvent{Kind: runtime.BuildEventCompleted, Digest: "sha256:abc"})
	out.send(runtime.BuildEvent{Kind: runtime.BuildEventLog, Message: "later"})
	got = drain(ch)
	if len(got) != 2 {
		t.Fatalf("events = %+v, want 2", got)
	}
	if got[0].Kind != runtime.BuildEventCompleted || got[0].Dropped != 3 {
		t.Errorf("completion = %+v, want Dropped 3", got[0])
	}
	if got[1].Dropped != 0 {
		t.Errorf("next event Dropped = %d, want 0", got[1].Dropped)
	}

	// A nil channel discards without counting or panicking.
	newBuildEventSender(nil).send(runtime.BuildEvent{Kind: runtime.BuildEventLog})
	var nilSender *buildEventSender
	nilSender.send(runtime.BuildEvent{Kind: runtime.BuildEventLog})
}

// TestStreamBuildOutput_CountsDrops: classic and BuildKit output of one
// build share the call's drop count.
func TestStreamBuildOutput_CountsDrops(t *testing.T) {
	const v, vn = "sha256:aaa", "[1/1] RUN example"
	body := buildStream(t,
		map[string]any{"stream": "Step 1/1 : RUN example\n"},
		traceMsg(statusResponse([][]byte{vertex(v, vn, false, true, false, "")}, nil)),
		traceMsg(statusResponse(nil, [][]byte{vertexLogOn(v, 1, "a\nb\nc\n")})),
	)
	ch := make(chan runtime.BuildEvent, 1)
	out := newBuildEventSender(ch)
	if err := streamBuildOutput(context.Background(), body, out); err != nil {
		t.Fatal(err)
	}
	// The classic line fits; START and three lines are dropped.
	if got := drain(ch); len(got) != 1 || got[0].Message != "Step 1/1 : RUN example" {
		t.Fatalf("events = %+v, want only the classic line", got)
	}
	out.send(runtime.BuildEvent{Kind: runtime.BuildEventCompleted, Digest: "sha256:abc"})
	if got := drain(ch); len(got) != 1 || got[0].Dropped != 4 {
		t.Errorf("completion = %+v, want Dropped 4", got)
	}
}
