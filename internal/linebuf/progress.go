package linebuf

import (
	"bytes"
	"regexp"
	"strings"
)

// Progress meters in command output come in two shapes.
//
// Carriage-return redraws ("(Reading database ... 5%\r(Reading
// database ... 10%\r…"): a bare '\r' moves the cursor back to the start
// of the line, so a terminal shows only the last state written before
// the '\n'. Output is folded the same way: FoldRedraws keeps the
// last state of a line, and a "\r\n" line ending is an ordinary line
// end. The states a terminal overwrites are not emitted.
//
// Meters drawn with plain newlines (wget's dot meter) are left alone:
// every line is still emitted, and IsProgressLine marks the ones that
// look like a meter so consumers can fold or hide them
// (runtime.BuildEvent.Progress, events.LifecycleOutputEvent.Progress).

// FoldRedraws returns the final state of one line of output (without
// its '\n'): the last of its '\r'-separated states that is not blank.
// Trailing '\r's are a line ending ("\r\n", or a redraw that wrote
// nothing after it), not a redraw, and are dropped. A blank state
// (spaces and terminal escape sequences only, as tools write to wipe a
// meter off the line) does not replace the state before it, so wiping
// a line does not lose what it last said. A line whose states are all
// blank folds to its last state. The result aliases line.
func FoldRedraws(line []byte) []byte {
	line = bytes.TrimRight(line, "\r")
	rest := line
	for {
		i := bytes.LastIndexByte(rest, '\r')
		state := rest[i+1:]
		if !isBlank(state) {
			return state
		}
		if i < 0 {
			break
		}
		rest = rest[:i]
	}
	// All blank: the last state, as a terminal would show it.
	return line[bytes.LastIndexByte(line, '\r')+1:]
}

// CompactRedraws shortens an unterminated line (one with no '\n') to
// the states FoldRedraws can still need: the last one, and when that
// is blank, the last one that is not (more output may yet be appended
// to the last state). A trailing '\r' is kept because it may yet turn
// out to start a "\r\n" line ending. Applied to a tail each time it
// grows, it keeps a meter that redraws without ever ending the line
// from growing the buffer, or from being split into pieces at
// MaxLineBytes. FoldRedraws of the result is FoldRedraws of tail.
// The result may alias tail.
//
// So that a blank state never pushes the state kept before it out
// through the split at MaxLineBytes, a blank state that would make
// the result longer than that is shortened from the front, by whole
// spaces and escape sequences. Should text later be written after it,
// the line's final state has fewer leading blanks than were written.
func CompactRedraws(tail []byte) []byte {
	body := bytes.TrimRight(tail, "\r")
	end := len(body)
	if end < len(tail) {
		end++ // keep one trailing '\r'
	}
	i := bytes.LastIndexByte(body, '\r')
	// The last state may still be growing: an escape sequence cut off
	// at its end may yet turn out to be one that clears the line.
	if i < 0 || !mayBeBlank(body[i+1:]) {
		return tail[i+1 : end]
	}
	prev := FoldRedraws(body[:i])
	if isBlank(prev) {
		return tail[i+1 : end]
	}
	last := tail[i+1 : end]
	if room := MaxLineBytes - len(prev) - 1; len(last) > room {
		last = dropBlankPrefix(last, len(last)-room)
	}
	out := make([]byte, 0, len(prev)+1+len(last))
	out = append(out, prev...)
	out = append(out, '\r')
	return append(out, last...)
}

// dropBlankPrefix drops at least n bytes from the front of b, a blank
// state (see mayBeBlank) and possibly a trailing '\r', cutting only
// between whole spaces, tabs and escape sequences. It never drops an
// unfinished escape sequence or the trailing '\r', so it may drop
// fewer than n bytes.
func dropBlankPrefix(b []byte, n int) []byte {
	k := 0
	for k < n && k < len(b) {
		switch b[k] {
		case ' ', '\t':
			k++
			continue
		case 0x1b:
			if j := csiEnd(b, k); j > 0 {
				k = j
				continue
			}
		}
		return b[k:] // unfinished escape sequence, or the trailing '\r'
	}
	return b[k:]
}

// isBlank reports whether b shows nothing on a terminal line: it holds
// only spaces, tabs and ANSI CSI escape sequences (ESC '[' parameters
// and a final byte, such as "\x1b[K", which clears the line).
func isBlank(b []byte) bool { return blank(b, false) }

// mayBeBlank is isBlank for output that may continue: an unfinished
// escape sequence at the end of b counts as blank.
func mayBeBlank(b []byte) bool { return blank(b, true) }

func blank(b []byte, unfinishedOK bool) bool {
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == ' ' || c == '\t':
		case c == 0x1b:
			j := csiEnd(b, i)
			if j < 0 {
				return false
			}
			if j == 0 {
				return unfinishedOK
			}
			i = j - 1
		default:
			return false
		}
	}
	return true
}

// csiEnd returns the end of the ANSI CSI escape sequence (ESC '['
// parameter and intermediate bytes, then a final byte) that starts at
// b[i], an ESC: the index just past it; 0 when b ends before the
// sequence is complete; -1 when the bytes there are not one.
func csiEnd(b []byte, i int) int {
	if i+1 == len(b) {
		return 0
	}
	if b[i+1] != '[' {
		return -1
	}
	j := i + 2
	for j < len(b) && b[j] >= 0x20 && b[j] <= 0x3f {
		j++
	}
	switch {
	case j-i-2 > maxCSIParams:
		return -1 // too long to be a sequence a terminal would honor
	case j == len(b):
		return 0
	case b[j] < 0x40 || b[j] > 0x7e:
		return -1
	}
	return j + 1
}

// FoldRedrawLines applies FoldRedraws to each '\n'-separated line of s.
func FoldRedrawLines(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = string(FoldRedraws([]byte(l)))
	}
	return strings.Join(lines, "\n")
}

// wgetDotMeter matches one line of wget's dot progress meter in any of
// its styles (default, binary, mega, giga):
//
//	    0K .......... .......... .......... .......... ..........  1% 1.20M 40s
//	 2048K .......... .......... .......... ...                 100% 3.10M=0.6s
//	32768K ........ ........ ........ ........ ........ ........ 50% 12.0M 2s
//
// It is anchored at both ends and requires the "<offset>K" prefix and
// clusters of nothing but dots, so ordinary text that happens to
// contain dots or a percentage does not match.
var wgetDotMeter = regexp.MustCompile(
	`^ *\d+[KMG] +` + // offset
		`\.{1,16}(?: \.{1,16})*` + // dot clusters
		`(?: +\d{1,3}%)?` + // percentage, when the size is known
		`(?: +\d+(?:\.\d+)?[BKMG]?(?:=(?:\d+(?:\.\d+)?[dhms] ?)+)?)?` + // rate, "=elapsed" on the last line
		`(?: +(?:\d+[dhms] ?)+)?` + // time left
		` *$`)

// IsProgressLine reports whether line, a whole line of command output
// after FoldRedraws, looks like a line of a progress meter drawn with
// plain newlines. It is deliberately conservative: a line it does not
// recognize is ordinary output.
func IsProgressLine(line string) bool {
	return wgetDotMeter.MatchString(line)
}

// maxCSIParams bounds the parameter and intermediate bytes of an
// escape sequence csiEnd accepts. Real ones have a few; a longer run
// is treated as text, so an unfinished sequence can't keep a tail
// growing past the line cap.
const maxCSIParams = 32

// SplitsAtCap reports whether the unterminated line tail, as
// CompactRedraws leaves it, is to be emitted in pieces: its first
// state is longer than MaxLineBytes. Only the first state counts,
// so a blank state after a kept one never sends the kept one out
// early; CompactRedraws keeps the blank state short enough that such
// a tail stays within a few bytes of MaxLineBytes.
func SplitsAtCap(tail []byte) bool {
	first := tail
	if i := bytes.IndexByte(tail, '\r'); i >= 0 {
		first = tail[:i]
	}
	return len(first) > MaxLineBytes
}
