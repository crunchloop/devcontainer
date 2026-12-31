package docker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/moby/moby/client"

	"github.com/crunchloop/devcontainer/runtime"
)

var _ runtime.LogTailer = (*Runtime)(nil)

// ContainerLogTail implements runtime.LogTailer: the daemon returns only
// the last opts.Lines lines, split by stream unless the container has a
// TTY, each with the time the daemon read it. The lines are ordered by
// that time rather than by where the daemon's log stored them, and the
// bounds keep the newest. The timestamps are not returned.
//
// The daemon reads stdout and stderr separately and stamps a line when
// it reads it, not when the process wrote it, so lines of the two
// streams written close together can still be out of order.
func (r *Runtime) ContainerLogTail(ctx context.Context, id string, opts runtime.LogTailOptions) (runtime.LogTail, error) {
	lines, maxBytes := opts.Lines, opts.MaxBytes
	if lines <= 0 {
		lines = runtime.DefaultLogTailLines
	}
	if maxBytes <= 0 {
		maxBytes = runtime.DefaultLogTailBytes
	}
	inspect, err := r.api.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		if isContainerNotFound(err) {
			return runtime.LogTail{}, &runtime.ContainerNotFoundError{ID: id, Err: err}
		}
		return runtime.LogTail{}, fmt.Errorf("ContainerInspect: %w", err)
	}
	tty := inspect.Container.Config != nil && inspect.Container.Config.Tty

	res, err := r.api.ContainerLogs(ctx, id, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Timestamps: true,
		// One more than asked, to tell whether older output exists.
		Tail: strconv.Itoa(lines + 1),
	})
	if err != nil {
		if isContainerNotFound(err) {
			return runtime.LogTail{}, &runtime.ContainerNotFoundError{ID: id, Err: err}
		}
		return runtime.LogTail{}, fmt.Errorf("ContainerLogs: %w", err)
	}
	rc, ok := res.(io.ReadCloser)
	if !ok {
		return runtime.LogTail{}, fmt.Errorf("ContainerLogs: result is not io.ReadCloser")
	}
	defer rc.Close()

	collector := &tailCollector{}
	stdout := &streamLines{stream: "stdout", out: collector}
	stderr := &streamLines{stream: "stderr", out: collector}
	if tty {
		_, err = io.Copy(stdout, rc)
	} else {
		err = stdcopy(stdout, stderr, rc)
	}
	if err != nil {
		return runtime.LogTail{}, fmt.Errorf("ContainerLogs: %w", err)
	}
	stdout.flush()
	stderr.flush()
	return boundLogTail(collector.sorted(), lines, maxBytes), nil
}

// tailCollector collects lines from both streams in the order the daemon
// framed them, each with the timestamp the daemon put in front of it.
type tailCollector struct {
	lines []timedLine
	// last is the newest timestamp seen, given to a line that has none.
	last time.Time
}

type timedLine struct {
	at   time.Time
	line runtime.LogLine
}

// sorted returns the lines ordered by timestamp. The sort is stable:
// lines with equal timestamps keep the daemon's order.
func (c *tailCollector) sorted() []runtime.LogLine {
	sort.SliceStable(c.lines, func(i, j int) bool { return c.lines[i].at.Before(c.lines[j].at) })
	out := make([]runtime.LogLine, len(c.lines))
	for i, l := range c.lines {
		out[i] = l.line
	}
	return out
}

func (c *tailCollector) add(stream string, raw []byte) {
	at, text, ok := cutTimestamp(raw)
	if ok {
		if at.After(c.last) {
			c.last = at
		}
	} else {
		at = c.last
	}
	c.lines = append(c.lines, timedLine{at: at, line: runtime.LogLine{Stream: stream, Text: string(text)}})
}

// cutTimestamp splits the daemon's "<RFC 3339 time> " prefix off a line.
func cutTimestamp(line []byte) (time.Time, []byte, bool) {
	i := bytes.IndexByte(line, ' ')
	if i <= 0 {
		return time.Time{}, line, false
	}
	at, err := time.Parse(time.RFC3339Nano, string(line[:i]))
	if err != nil {
		return time.Time{}, line, false
	}
	return at, line[i+1:], true
}

// streamLines splits one stream's bytes into lines. Each line starts
// with the daemon's timestamp.
type streamLines struct {
	stream  string
	out     *tailCollector
	partial []byte
	// continued is set when a frame starts in the middle of a line.
	continued bool
}

// StartFrame is called by stdcopy before each frame. The daemon writes
// one log message per frame, and a line longer than the daemon's buffer
// arrives as several messages, each with its own timestamp: the copies
// after the first are dropped.
func (s *streamLines) StartFrame() {
	s.continued = len(s.partial) > 0
}

func (s *streamLines) Write(p []byte) (int, error) {
	n := len(p)
	if s.continued {
		s.continued = false
		if _, rest, ok := cutTimestamp(p); ok {
			p = rest
		}
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.partial = append(s.partial, p...)
			break
		}
		s.partial = append(s.partial, p[:i]...)
		s.emit()
		p = p[i+1:]
	}
	return n, nil
}

func (s *streamLines) flush() {
	if len(s.partial) > 0 {
		s.emit()
	}
}

func (s *streamLines) emit() {
	s.out.add(s.stream, bytes.TrimSuffix(s.partial, []byte("\r")))
	s.partial = s.partial[:0]
}

// boundLogTail keeps the newest of all within maxLines lines and
// maxBytes bytes of text.
func boundLogTail(all []runtime.LogLine, maxLines, maxBytes int) runtime.LogTail {
	tail := runtime.LogTail{}
	if len(all) > maxLines {
		all = all[len(all)-maxLines:]
		tail.Truncated = true
	}
	total := 0
	start := len(all)
	for start > 0 {
		size := len(all[start-1].Text)
		if total+size > maxBytes {
			break
		}
		total += size
		start--
	}
	if start > 0 {
		tail.Truncated = true
		if start == len(all) {
			// The newest line alone is over the bound: keep its start.
			last := all[len(all)-1]
			last.Text = cutUTF8(last.Text, maxBytes)
			tail.Lines = []runtime.LogLine{last}
			return tail
		}
	}
	tail.Lines = append([]runtime.LogLine(nil), all[start:]...)
	return tail
}

// cutUTF8 is s cut to at most n bytes, on a rune boundary.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
