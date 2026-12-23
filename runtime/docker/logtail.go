package docker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"unicode/utf8"

	"github.com/moby/moby/client"

	"github.com/crunchloop/devcontainer/runtime"
)

var _ runtime.LogTailer = (*Runtime)(nil)

// ContainerLogTail implements runtime.LogTailer: the daemon returns only
// the last opts.Lines lines, split by stream unless the container has a
// TTY, and the byte bound keeps the newest of those.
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
	return boundLogTail(collector.lines, lines, maxBytes), nil
}

// tailCollector collects lines from both streams in the order the daemon
// framed them.
type tailCollector struct {
	lines []runtime.LogLine
}

// streamLines splits one stream's bytes into lines.
type streamLines struct {
	stream  string
	out     *tailCollector
	partial []byte
}

func (s *streamLines) Write(p []byte) (int, error) {
	n := len(p)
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
	text := string(bytes.TrimSuffix(s.partial, []byte("\r")))
	s.out.lines = append(s.out.lines, runtime.LogLine{Stream: s.stream, Text: text})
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
