package devcontainer

import (
	"bytes"
	"io"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/crunchloop/devcontainer/events"
	"github.com/crunchloop/devcontainer/internal/linebuf"
)

// lifecycleTailBytes bounds how much of each output stream of a
// lifecycle command is kept for LifecycleError.Stdout / Stderr: the
// last lifecycleTailBytes bytes, so the end of the output, which
// usually says why a command failed, is what survives. The full
// output reaches the caller line by line as LifecycleOutputEvents.
const lifecycleTailBytes = 64 << 10

// hookOutput streams the output of one lifecycle hook (one
// config.LifecycleCommand, which may name several commands that run in
// parallel) to the event bus as LifecycleOutputEvents, and counts the
// events the caller's channel did not take.
type hookOutput struct {
	bus     *eventBus // nil when nobody listens
	phase   string
	dropped atomic.Int64
}

// newHookOutput returns the output sink of one hook of phase. bus may
// be nil.
func newHookOutput(bus *eventBus, phase string) *hookOutput {
	if !bus.listening() {
		bus = nil
	}
	return &hookOutput{bus: bus, phase: phase}
}

// command returns the sink of one of the hook's commands: name is the
// command's name in the object form, "" otherwise.
func (h *hookOutput) command(name string) *commandOutput {
	c := &commandOutput{hook: h, name: name}
	if h.bus != nil {
		c.stdout.lines = linebuf.NewSplitter(c.emitter("stdout"))
		c.stderr.lines = linebuf.NewSplitter(c.emitter("stderr"))
	}
	return c
}

// takeDropped returns the number of output events dropped since the
// last call, and resets it.
func (h *hookOutput) takeDropped() int {
	return int(h.dropped.Swap(0))
}

// commandOutput is the stdout and stderr of one lifecycle command: each
// stream is split into lines for the bus and its tail kept for
// LifecycleError. Its writers are safe for concurrent use, so a runtime
// may write the two streams from different goroutines.
type commandOutput struct {
	hook *hookOutput
	name string

	mu             sync.Mutex // guards the fields below
	stdout, stderr streamOutput
	done           bool // flushed: later writes are ignored
}

type streamOutput struct {
	lines *linebuf.Splitter // nil when nobody listens
	tail  tailBuffer
}

func (c *commandOutput) emitter(stream string) func(line string, progress bool) {
	return func(line string, progress bool) {
		ev := events.LifecycleOutputEvent{
			Phase:    c.hook.phase,
			Name:     c.name,
			Stream:   stream,
			Line:     line,
			Progress: progress,
		}
		if !c.hook.bus.send(ev) {
			c.hook.dropped.Add(1)
		}
	}
}

// Stdout and Stderr return the writers the command's streams go to.
func (c *commandOutput) Stdout() io.Writer { return streamWriter{c, &c.stdout} }
func (c *commandOutput) Stderr() io.Writer { return streamWriter{c, &c.stderr} }

// flush emits the unterminated last line of each stream, stdout first.
// Call it when the exec has returned. Output written after it is
// ignored, so no output event follows the command's completion: a
// runtime may still be copying output when it returns early, as on
// cancellation.
func (c *commandOutput) flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.done = true
	for _, s := range []*streamOutput{&c.stdout, &c.stderr} {
		if s.lines != nil {
			s.lines.Flush()
		}
	}
}

// tails returns the bounded tails of stdout and stderr.
func (c *commandOutput) tails() (stdout, stderr string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stdout.tail.String(), c.stderr.tail.String()
}

type streamWriter struct {
	c *commandOutput
	s *streamOutput
}

func (w streamWriter) Write(p []byte) (int, error) {
	w.c.mu.Lock()
	defer w.c.mu.Unlock()
	if w.c.done {
		return len(p), nil
	}
	w.s.tail.Write(p)
	if w.s.lines != nil {
		_, _ = w.s.lines.Write(p)
	}
	return len(p), nil
}

// tailBuffer keeps the last lifecycleTailBytes bytes written to it.
type tailBuffer struct {
	b         []byte
	truncated bool
}

func (t *tailBuffer) Write(p []byte) {
	t.b = append(t.b, p...)
	// Trim once the buffer has doubled, so trimming stays amortized.
	if len(t.b) > 2*lifecycleTailBytes {
		t.b = append(t.b[:0], t.b[len(t.b)-lifecycleTailBytes:]...)
		t.truncated = true
	}
}

// String returns the kept tail. When earlier output was cut off, the
// tail starts at a line start if one is near, else at a rune start, so
// it does not open with a fragment.
func (t *tailBuffer) String() string {
	b, cut := t.b, t.truncated
	if len(b) > lifecycleTailBytes {
		b, cut = b[len(b)-lifecycleTailBytes:], true
	}
	if cut {
		if i := bytes.IndexByte(b, '\n'); i >= 0 && i < linebuf.MaxLineBytes {
			b = b[i+1:]
		} else {
			for i := 0; i < utf8.UTFMax && i < len(b) && !utf8.RuneStart(b[0]); i++ {
				b = b[1:]
			}
		}
	}
	return string(b)
}

// replay passes output that was captured whole, rather than written as
// the command ran, through the sink: all of stdout's lines, then
// stderr's.
func (c *commandOutput) replay(stdout, stderr string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range []struct {
		out  *streamOutput
		data string
	}{{&c.stdout, stdout}, {&c.stderr, stderr}} {
		if s.data == "" {
			continue
		}
		s.out.tail.Write([]byte(s.data))
		if s.out.lines != nil {
			_, _ = s.out.lines.Write([]byte(s.data))
			s.out.lines.Flush()
		}
	}
}

// emitLifecycleCompleted sends ev, which carries the count of its
// command's dropped output events. If ev is dropped too, the bus owes
// the caller a report of ev and of the drops it carried.
func emitLifecycleCompleted(bus *eventBus, ev events.LifecycleCompletedEvent) {
	if !bus.send(ev) {
		bus.addLost(ev.Dropped + 1)
	}
}
