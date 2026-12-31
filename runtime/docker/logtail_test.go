package docker

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/crunchloop/devcontainer/runtime"
)

func TestStreamLines_SplitsAndJoinsWrites(t *testing.T) {
	c := &tailCollector{}
	out := &streamLines{stream: "stdout", out: c}
	errw := &streamLines{stream: "stderr", out: c}
	_, _ = out.Write([]byte("one\r\ntw"))
	_, _ = errw.Write([]byte("oops\n"))
	_, _ = out.Write([]byte("o\nthree"))
	out.flush()
	errw.flush()
	want := []runtime.LogLine{
		{Stream: "stdout", Text: "one"},
		{Stream: "stderr", Text: "oops"},
		{Stream: "stdout", Text: "two"},
		{Stream: "stdout", Text: "three"},
	}
	if len(c.lines) != len(want) {
		t.Fatalf("lines=%v, want %v", c.lines, want)
	}
	for i := range want {
		if c.lines[i].line != want[i] {
			t.Errorf("line %d=%v, want %v", i, c.lines[i].line, want[i])
		}
	}
}

func TestBoundLogTail_KeepsTheNewest(t *testing.T) {
	var all []runtime.LogLine
	for i := 0; i < 10; i++ {
		all = append(all, runtime.LogLine{Stream: "stderr", Text: strings.Repeat(string(rune('a'+i)), 10)})
	}

	tail := boundLogTail(all, 100, 1000)
	if len(tail.Lines) != 10 || tail.Truncated {
		t.Errorf("within bounds: %d lines, truncated=%v", len(tail.Lines), tail.Truncated)
	}

	tail = boundLogTail(all, 3, 1000)
	if len(tail.Lines) != 3 || !tail.Truncated || tail.Lines[0].Text[0] != 'h' || tail.Lines[2].Text[0] != 'j' {
		t.Errorf("line bound: %v truncated=%v", tail.Lines, tail.Truncated)
	}

	tail = boundLogTail(all, 100, 25)
	if len(tail.Lines) != 2 || !tail.Truncated || tail.Lines[0].Text[0] != 'i' {
		t.Errorf("byte bound: %v truncated=%v", tail.Lines, tail.Truncated)
	}

	long := []runtime.LogLine{{Stream: "stdout", Text: "short"}, {Stream: "stdout", Text: strings.Repeat("é", 20)}}
	tail = boundLogTail(long, 100, 9)
	if len(tail.Lines) != 1 || !tail.Truncated || tail.Lines[0].Text != "éééé" {
		t.Errorf("one line over the bound: %q truncated=%v", tail.Lines, tail.Truncated)
	}
}

// logFrame is one multiplexed frame as the daemon writes it for a log
// message read at the given time.
func logFrame(stream byte, at time.Time, msg string) []byte {
	payload := at.UTC().Format("2006-01-02T15:04:05.000000000Z07:00") + " " + msg
	header := make([]byte, headerSize)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	return append(header, payload...)
}

// readTail runs framed daemon output through the same path as
// ContainerLogTail.
func readTail(t *testing.T, framed []byte, lines, maxBytes int) runtime.LogTail {
	t.Helper()
	c := &tailCollector{}
	out := &streamLines{stream: "stdout", out: c}
	errw := &streamLines{stream: "stderr", out: c}
	if err := stdcopy(out, errw, bytes.NewReader(framed)); err != nil {
		t.Fatalf("stdcopy: %v", err)
	}
	out.flush()
	errw.flush()
	return boundLogTail(c.sorted(), lines, maxBytes)
}

// The daemon's log can hold lines in another order than their
// timestamps: here the newest line, on stderr, comes before the last
// stdout lines. Ordered by timestamp, it comes last, survives the line
// and byte bounds, and its timestamp is gone.
func TestContainerLogTail_OrdersByTimestamp(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var framed []byte
	for i := 1; i <= 60; i++ {
		if i == 45 {
			framed = append(framed, logFrame(streamStderr, base.Add(61*time.Millisecond), "fatal: bad config\n")...)
		}
		framed = append(framed, logFrame(streamStdout, base.Add(time.Duration(i)*time.Millisecond), fmt.Sprintf("line %d\n", i))...)
	}

	for _, tc := range []struct {
		name            string
		lines, maxBytes int
		want            int
	}{
		{"within bounds", 100, 1 << 20, 61},
		{"line bound", 50, 1 << 20, 50},
		{"byte bound", 100, 40, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tail := readTail(t, framed, tc.lines, tc.maxBytes)
			if len(tail.Lines) != tc.want || tail.Truncated != (tc.want < 61) {
				t.Fatalf("%d lines, truncated=%v; want %d", len(tail.Lines), tail.Truncated, tc.want)
			}
			if got, want := tail.Lines[len(tail.Lines)-1], (runtime.LogLine{Stream: "stderr", Text: "fatal: bad config"}); got != want {
				t.Errorf("last line = %+v, want %+v", got, want)
			}
			if got, want := tail.Lines[len(tail.Lines)-2], (runtime.LogLine{Stream: "stdout", Text: "line 60"}); got != want {
				t.Errorf("line before the last = %+v, want %+v", got, want)
			}
			for i := 0; i < len(tail.Lines)-1; i++ {
				if want := fmt.Sprintf("line %d", 62-len(tail.Lines)+i); tail.Lines[i].Text != want {
					t.Errorf("line %d = %q, want %q", i, tail.Lines[i].Text, want)
				}
			}
		})
	}
}

// Lines with the same timestamp keep the daemon's order, and a line
// with no timestamp sorts after the line before it.
func TestContainerLogTail_StableOrder(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	framed := logFrame(streamStdout, at, "b\n")
	framed = append(framed, logFrame(streamStderr, at, "a\n")...)
	framed = append(framed, logFrame(streamStdout, at.Add(-time.Second), "first\n")...)
	header := make([]byte, headerSize)
	header[0] = streamStderr
	binary.BigEndian.PutUint32(header[4:], uint32(len("no timestamp\n")))
	framed = append(append(framed, header...), "no timestamp\n"...)
	framed = append(framed, logFrame(streamStdout, at.Add(time.Second), "last\n")...)

	tail := readTail(t, framed, 100, 1<<20)
	want := []runtime.LogLine{
		{Stream: "stdout", Text: "first"},
		{Stream: "stdout", Text: "b"},
		{Stream: "stderr", Text: "a"},
		{Stream: "stderr", Text: "no timestamp"},
		{Stream: "stdout", Text: "last"},
	}
	if fmt.Sprint(tail.Lines) != fmt.Sprint(want) {
		t.Errorf("lines = %v, want %v", tail.Lines, want)
	}
}

// A line longer than the daemon's buffer arrives as several messages,
// each with its own timestamp; the line is joined without them.
func TestContainerLogTail_JoinsLongLine(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	framed := logFrame(streamStdout, at, "aaaa")
	framed = append(framed, logFrame(streamStdout, at, "bbbb")...)
	framed = append(framed, logFrame(streamStdout, at, "cc\n")...)
	framed = append(framed, logFrame(streamStderr, at.Add(time.Millisecond), "next\n")...)

	tail := readTail(t, framed, 100, 1<<20)
	want := []runtime.LogLine{{Stream: "stdout", Text: "aaaabbbbcc"}, {Stream: "stderr", Text: "next"}}
	if fmt.Sprint(tail.Lines) != fmt.Sprint(want) {
		t.Errorf("lines = %v, want %v", tail.Lines, want)
	}
}
