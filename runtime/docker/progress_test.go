package docker

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/crunchloop/devcontainer/internal/linebuf"
	"github.com/crunchloop/devcontainer/runtime"
)

// logEvent is the part of a log BuildEvent the progress tests compare.
type logEvent struct {
	Line     string
	Progress bool
}

func logEvents(evs []runtime.BuildEvent) []logEvent {
	var out []logEvent
	for _, e := range evs {
		if e.Kind == runtime.BuildEventLog {
			out = append(out, logEvent{e.Message, e.Progress})
		}
	}
	return out
}

func assertLogEvents(t *testing.T, got []runtime.BuildEvent, want []logEvent) {
	t.Helper()
	gl := logEvents(got)
	if len(gl) != len(want) {
		t.Fatalf("log events = %d, want %d:\n got  %+v\n want %+v", len(gl), len(want), gl, want)
	}
	for i := range want {
		if gl[i] != want[i] {
			t.Errorf("event[%d] = %+v, want %+v", i, gl[i], want[i])
		}
	}
}

func TestBuildkitTrace_FoldsCarriageReturnRedraws(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 64)
	const v, vn = "sha256:aaa", "[1/1] RUN install"
	feed(t, d, ch, [][]byte{vertex(v, vn, false, true, false, "")}, nil)

	// Redraws arrive in chunks that split them anywhere, including
	// between a '\r' and the '\n' of a "\r\n" line ending.
	chunks := []string{
		"(Reading database ... ",
		"\r(Reading database ... 5%",
		"\r(Reading database ... 50%\r(Reading data",
		"base ... 100%\r(Reading database ... 123 files installed.)\n",
		"Setting up example (1.0) ...\r",
		"\nDone.\r\n",
	}
	for _, c := range chunks {
		feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, c)})
	}
	assertLines(t, drain(ch), []logLine{
		{v, vn, "stdout", "(Reading database ... 123 files installed.)"},
		{v, vn, "stdout", "Setting up example (1.0) ..."},
		{v, vn, "stdout", "Done."},
	})
}

func TestBuildkitTrace_RedrawTailStaysBounded(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 64)
	const v = "sha256:aaa"
	key := lineKey{vertex: v, stream: 2}

	// A meter that redraws far more than maxLogLineBytes without ever
	// ending its line is neither emitted in pieces nor buffered whole.
	total := 0
	for i := 0; i <= 5000; i++ {
		chunk := fmt.Sprintf("\rDownloading example.bin %5.1f%% [%d/5000]", float64(i)/50, i)
		total += len(chunk)
		feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 2, chunk)})
		if b := d.partial[key]; b == nil || len(b.data) > 64 {
			t.Fatalf("after redraw %d: buffer %v, want the latest redraw only", i, b)
		}
	}
	if total <= 4*maxLogLineBytes {
		t.Fatalf("test output %d bytes, want well over maxLogLineBytes", total)
	}
	if got := logLines(drain(ch)); len(got) != 0 {
		t.Fatalf("redraws emitted before the line ended: %d lines", len(got))
	}

	// The final state is not lost: it goes out at completion.
	feed(t, d, ch, [][]byte{vertex(v, "[1/1] RUN fetch", false, true, true, "")}, nil)
	assertLines(t, drain(ch), []logLine{{v, "[1/1] RUN fetch", "stderr", "Downloading example.bin 100.0% [5000/5000]"}})
}

func TestBuildkitTrace_RedrawFinalStateFlushed(t *testing.T) {
	cases := map[string]string{
		"ends with redraw":       "10%\r20%\r30%",
		"ends with carriage ret": "10%\r20%\r30%\r",
	}
	for name, out := range cases {
		t.Run(name, func(t *testing.T) {
			const v, vn = "sha256:aaa", "[1/1] RUN fetch"
			body := buildStream(t,
				traceMsg(statusResponse([][]byte{vertex(v, vn, false, true, false, "")}, nil)),
				traceMsg(statusResponse(nil, [][]byte{vertexLogOn(v, 1, out)})),
			)
			ch := make(chan runtime.BuildEvent, 16)
			if err := streamBuildOutput(context.Background(), body, newBuildEventSender(ch)); err != nil {
				t.Fatal(err)
			}
			assertLines(t, drain(ch), []logLine{{v, vn, "stdout", "30%"}})
		})
	}
}

func TestBuildkitTrace_OverLimitRedrawKeepsBounds(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)
	const v = "sha256:aaa"

	// One redraw state longer than the cap is still split at the cap;
	// the state drawn over it replaces only what is still buffered.
	long := strings.Repeat("x", maxLogLineBytes+10)
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, long)})
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, "\rshort\n")})
	assertLines(t, drain(ch), []logLine{
		{v, "", "stdout", long[:maxLogLineBytes]},
		{v, "", "stdout", "short"},
	})

	// A complete line with redraws is folded before it is split.
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, long+"\rdone\n")})
	assertLines(t, drain(ch), []logLine{{v, "", "stdout", "done"}})
}

func TestBuildkitTrace_FlagsDotMeterLines(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 64)
	const v = "sha256:aaa"

	out := strings.Join([]string{
		"--2026-01-01 00:00:00--  http://example.invalid/example.bin",
		"Length: 102400 (100K) [application/octet-stream]",
		"",
		"     0K .......... .......... .......... .......... .......... 50% 1.00M 0s",
		"    50K .......... .......... .......... .......... .......... 100% 2.00M=0.07s",
		"",
		"Saved example.bin ... 100% complete.",
		"Reading package lists... Done",
		"",
	}, "\n")
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 2, out)})
	// Every line still goes out; only the meter's are flagged.
	assertLogEvents(t, drain(ch), []logEvent{
		{"--2026-01-01 00:00:00--  http://example.invalid/example.bin", false},
		{"Length: 102400 (100K) [application/octet-stream]", false},
		{"     0K .......... .......... .......... .......... .......... 50% 1.00M 0s", true},
		{"    50K .......... .......... .......... .......... .......... 100% 2.00M=0.07s", true},
		{"Saved example.bin ... 100% complete.", false},
		{"Reading package lists... Done", false},
	})
}

func TestBuildkitTrace_OrdinaryLinesUntouched(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 64)
	const v = "sha256:aaa"

	lines := []string{
		"Unpacking example-tool (1.2.3-1) ...",
		"Coverage: 87.5% of statements",
		"...",
		"   10K ... of 20K .... copied",
		"Loading.......... done 100%",
		"crlf line",
	}
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, strings.Join(lines[:5], "\n")+"\ncrlf line\r\n")})
	var want []logEvent
	for _, l := range lines {
		want = append(want, logEvent{l, false})
	}
	assertLogEvents(t, drain(ch), want)
}

func TestStreamBuildOutput_ClassicBuilderFoldsRedraws(t *testing.T) {
	body := buildStream(t,
		map[string]any{"stream": "10%\r50%\r100%\n"},
		map[string]any{"stream": "Step 2/2 : RUN echo 50% ...\n"},
		map[string]any{"stream": "     0K .......... .......... 50% 1.00M 0s\n"},
		map[string]any{"stream": "a\rb\nc\r\n"},
	)
	ch := make(chan runtime.BuildEvent, 16)
	if err := streamBuildOutput(context.Background(), body, newBuildEventSender(ch)); err != nil {
		t.Fatal(err)
	}
	assertLogEvents(t, drain(ch), []logEvent{
		{"100%", false},
		{"Step 2/2 : RUN echo 50% ...", false},
		{"     0K .......... .......... 50% 1.00M 0s", true},
		{"b\nc", false},
	})
}

func TestStreamComposeOutput(t *testing.T) {
	out := "Building example\r\n" +
		"10%\r50%\r100%\n" +
		"     0K .......... .......... 50% 1.00M 0s\n" +
		"Container example-1 ... 100% done\n" +
		strings.Repeat("\rwaiting ...", 2000) + "\rready"
	ch := make(chan runtime.BuildEvent, 16)
	// One byte at a time, so redraws and "\r\n" are split everywhere.
	streamComposeOutput(iotest.OneByteReader(strings.NewReader(out)), newBuildEventSender(ch))
	assertLogEvents(t, drain(ch), []logEvent{
		{"Building example", false},
		{"100%", false},
		{"     0K .......... .......... 50% 1.00M 0s", true},
		{"Container example-1 ... 100% done", false},
		{"ready", false},
	})
}

func TestStreamComposeOutput_CapsLines(t *testing.T) {
	long := strings.Repeat("y", maxLogLineBytes+10)
	ch := make(chan runtime.BuildEvent, 16)
	streamComposeOutput(strings.NewReader(long+"\n"+long), newBuildEventSender(ch))
	assertLogEvents(t, drain(ch), []logEvent{
		{long[:maxLogLineBytes], false},
		{long[maxLogLineBytes:], false},
		{long[:maxLogLineBytes], false},
		{long[maxLogLineBytes:], false},
	})
}

// maxTail bounds an unterminated tail as linebuf leaves it.
const maxTail = linebuf.MaxTailBytes

// TestBuildkitTrace_LongBlankRedrawKeepsState: a blank redraw longer
// than the line cap neither sends the state before it out early nor
// comes out as a whitespace line.
func TestBuildkitTrace_LongBlankRedrawKeepsState(t *testing.T) {
	cases := []struct {
		name, end string
		want      []logLine
	}{
		{"later redraw", "\r20%\n", []logLine{{"sha256:aaa", "", "stdout", "20%"}}},
		{"no later redraw", "\n", []logLine{{"sha256:aaa", "", "stdout", "10%"}}},
		{"clear-line escape", "\x1b[K\r\n", []logLine{{"sha256:aaa", "", "stdout", "10%"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := newBuildkitTraceDecoder()
			ch := make(chan runtime.BuildEvent, 16)
			const v = "sha256:aaa"
			key := lineKey{vertex: v, stream: 1}
			feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, "10%\r")})
			for i := 0; i < 5; i++ {
				feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, strings.Repeat(" ", maxLogLineBytes/2))})
				if b := d.partial[key]; b == nil || len(b.data) > maxTail {
					t.Fatalf("after %d blank chunks: tail %d bytes, want at most %d", i+1, len(b.data), maxTail)
				}
			}
			if got := logLines(drain(ch)); len(got) != 0 {
				t.Fatalf("emitted before the line ended: %+v", got)
			}
			feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, c.end)})
			assertLines(t, drain(ch), c.want)
		})
	}

	// Without a line end, the kept state is what goes out at completion.
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)
	const v, vn = "sha256:bbb", "[1/1] RUN fetch"
	feed(t, d, ch, [][]byte{vertex(v, vn, false, true, false, "")}, nil)
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, "10%\r"+strings.Repeat(" ", 2*maxLogLineBytes))})
	feed(t, d, ch, [][]byte{vertex(v, vn, false, true, true, "")}, nil)
	assertLines(t, drain(ch), []logLine{{v, vn, "stdout", "10%"}})
}

// TestBuildkitTrace_TailBounded: whatever mix of long states, blank
// redraws and unfinished escape sequences arrives, an unterminated
// tail stays within maxTail.
func TestBuildkitTrace_TailBounded(t *testing.T) {
	pieces := []string{
		strings.Repeat("p", maxLogLineBytes),
		strings.Repeat("q", maxLogLineBytes+7),
		strings.Repeat(" ", maxLogLineBytes),
		"\r", "\r\r", "\x1b[", "\x1b[2", "K", "\x1b[K",
		"\x1b[" + strings.Repeat("1", 100), // too long to be an escape sequence
		"10%", " ",
	}
	rng := rand.New(rand.NewSource(2))
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 1024)
	const v = "sha256:aaa"
	key := lineKey{vertex: v, stream: 1}
	for n := 0; n < 2000; n++ {
		feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, pieces[rng.Intn(len(pieces))])})
		drain(ch)
		if b := d.partial[key]; b != nil && len(b.data) > maxTail {
			t.Fatalf("step %d: tail %d bytes, want at most %d", n, len(b.data), maxTail)
		}
	}
}

func TestStreamComposeOutput_LongBlankRedrawKeepsState(t *testing.T) {
	blank := strings.Repeat(" ", 2*maxLogLineBytes)
	for in, want := range map[string]string{
		"10%\r" + blank + "\r20%\n": "20%",
		"10%\r" + blank + "\n":      "10%",
		"10%\r" + blank:             "10%",
	} {
		ch := make(chan runtime.BuildEvent, 16)
		streamComposeOutput(strings.NewReader(in), newBuildEventSender(ch))
		assertLogEvents(t, drain(ch), []logEvent{{want, false}})
	}
}

func TestStreamBuildOutput_ClassicLongBlankRedraw(t *testing.T) {
	blank := strings.Repeat(" ", 2*maxLogLineBytes)
	body := buildStream(t,
		map[string]any{"stream": "10%\r" + blank + "\r20%\n"},
		map[string]any{"stream": "10%\r" + blank + "\n"},
	)
	ch := make(chan runtime.BuildEvent, 16)
	if err := streamBuildOutput(context.Background(), body, newBuildEventSender(ch)); err != nil {
		t.Fatal(err)
	}
	assertLogEvents(t, drain(ch), []logEvent{{"20%", false}, {"10%", false}})
}

// TestBuildkitTrace_FullLengthStateThenBlank: a kept state of the full
// line cap, then a blank redraw that can't be shortened (an unfinished
// escape sequence), is held, not split, and goes out once.
func TestBuildkitTrace_FullLengthStateThenBlank(t *testing.T) {
	d := newBuildkitTraceDecoder()
	ch := make(chan runtime.BuildEvent, 16)
	const v = "sha256:aaa"
	full := strings.Repeat("p", maxLogLineBytes)
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, full)})
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, "\r   \x1b[2")})
	if got := logLines(drain(ch)); len(got) != 0 {
		t.Fatalf("emitted before the line ended: %d lines", len(got))
	}
	feed(t, d, ch, nil, [][]byte{vertexLogOn(v, 1, "K\n")})
	assertLines(t, drain(ch), []logLine{{v, "", "stdout", full}})
}
