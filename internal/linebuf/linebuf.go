// Package linebuf turns a command's output, written in chunks that may
// end mid-line, into whole lines the way a terminal would show them:
// partial lines are joined, carriage-return redraws are folded to the
// line's final state, and lines are capped at MaxLineBytes. It is
// shared by the build output the runtime reports and the lifecycle
// command output the engine reports, so both read alike.
package linebuf

import (
	"bytes"
	"unicode/utf8"
)

// MaxLineBytes caps one emitted line. A longer line, or an
// unterminated one that grows past it, is emitted in pieces of at most
// this size.
const MaxLineBytes = 16 << 10

// MaxTailBytes bounds an unterminated tail as CompactRedraws and
// SplitsAtCap leave it: a state of at most MaxLineBytes, then at most a
// '\r', an unfinished escape sequence and a trailing '\r'. It is the
// most a Splitter holds between writes.
const MaxTailBytes = MaxLineBytes + 1 + 2 + maxCSIParams + 1

// LineCut returns where to split b (len(b) > limit) so the first piece
// is at most limit bytes and, when b is valid UTF-8, ends on a rune
// boundary.
func LineCut(b []byte, limit int) int {
	for cut := limit; cut > limit-utf8.UTFMax && cut > 0; cut-- {
		if utf8.RuneStart(b[cut]) {
			return cut
		}
	}
	return limit
}

// Splitter is an io.Writer that splits one stream of output into
// lines and passes each to its emit function, folded to its final
// state (FoldRedraws), capped at MaxLineBytes and flagged when it
// looks like a progress meter (IsProgressLine). Empty lines are
// dropped. The unterminated tail is compacted to its latest redraws as
// it grows (CompactRedraws), so a Splitter holds at most MaxTailBytes
// between writes; a tail whose first state grows past MaxLineBytes is
// emitted in pieces. Call Flush when the stream ends to emit the tail.
//
// A Splitter is not safe for concurrent use.
type Splitter struct {
	emit func(line string, progress bool)
	buf  []byte
}

// NewSplitter returns a Splitter that passes each line to emit.
func NewSplitter(emit func(line string, progress bool)) *Splitter {
	return &Splitter{emit: emit}
}

// Write emits every line p completes and keeps the unterminated tail.
// It always consumes all of p.
func (s *Splitter) Write(p []byte) (int, error) {
	s.buf = append(s.buf, p...)
	rest := s.buf
	for {
		nl := bytes.IndexByte(rest, '\n')
		if nl < 0 {
			break
		}
		s.emitLine(rest[:nl])
		rest = rest[nl+1:]
	}
	rest = CompactRedraws(rest)
	for SplitsAtCap(rest) {
		cut := LineCut(rest, MaxLineBytes)
		s.emitLine(rest[:cut])
		rest = rest[cut:]
	}
	// Move the tail to the front so the buffer does not grow with
	// the stream.
	s.buf = append(s.buf[:0], rest...)
	return len(p), nil
}

// Flush emits the unterminated tail, if any, as a line.
func (s *Splitter) Flush() {
	s.emitLine(s.buf)
	s.buf = s.buf[:0]
}

// emitLine emits one line, folded to its final state and split at
// MaxLineBytes. An empty line is dropped.
func (s *Splitter) emitLine(line []byte) {
	line = FoldRedraws(line)
	for len(line) > 0 {
		cut := len(line)
		if cut > MaxLineBytes {
			cut = LineCut(line, MaxLineBytes)
		}
		msg := string(line[:cut])
		line = line[cut:]
		s.emit(msg, IsProgressLine(msg))
	}
}
