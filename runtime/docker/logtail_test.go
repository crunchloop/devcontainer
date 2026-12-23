package docker

import (
	"strings"
	"testing"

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
		if c.lines[i] != want[i] {
			t.Errorf("line %d=%v, want %v", i, c.lines[i], want[i])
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
