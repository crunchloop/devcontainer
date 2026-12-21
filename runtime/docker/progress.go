package docker

import (
	"bytes"
	"regexp"
	"strings"
)

// Progress meters in build output come in two shapes.
//
// Carriage-return redraws ("(Reading database ... 5%\r(Reading
// database ... 10%\r…"): a bare '\r' moves the cursor back to the start
// of the line, so a terminal shows only the last state written before
// the '\n'. Build output is folded the same way: foldRedraws keeps the
// last state of a line, and a "\r\n" line ending is an ordinary line
// end. The states a terminal overwrites are not emitted.
//
// Meters drawn with plain newlines (wget's dot meter) are left alone:
// every line is still emitted, and isProgressLine marks the ones that
// look like a meter so consumers can fold or hide them
// (runtime.BuildEvent.Progress).

// foldRedraws returns the final state of one line of output (without
// its '\n'): the last of its '\r'-separated states that is not blank.
// Trailing '\r's are a line ending ("\r\n", or a redraw that wrote
// nothing after it), not a redraw, and are dropped. A blank state
// (spaces and terminal escape sequences only, as tools write to wipe a
// meter off the line) does not replace the state before it, so wiping
// a line does not lose what it last said. A line whose states are all
// blank folds to its last state. The result aliases line.
func foldRedraws(line []byte) []byte {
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

// compactRedraws shortens an unterminated line (one with no '\n') to
// the states foldRedraws can still need: the last one, and when that
// is blank, the last one that is not (more output may yet be appended
// to the last state). A trailing '\r' is kept because it may yet turn
// out to start a "\r\n" line ending. Applied to a tail each time it
// grows, it keeps a meter that redraws without ever ending the line
// from growing the buffer, or from being split into pieces at
// maxLogLineBytes. foldRedraws of the result is foldRedraws of tail.
// The result may alias tail.
func compactRedraws(tail []byte) []byte {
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
	prev := foldRedraws(body[:i])
	if isBlank(prev) {
		return tail[i+1 : end]
	}
	out := make([]byte, 0, len(prev)+1+end-i-1)
	out = append(out, prev...)
	out = append(out, '\r')
	return append(out, tail[i+1:end]...)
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
			if i+1 == len(b) {
				return unfinishedOK
			}
			if b[i+1] != '[' {
				return false
			}
			j := i + 2
			for j < len(b) && b[j] >= 0x20 && b[j] <= 0x3f { // parameter and intermediate bytes
				j++
			}
			if j == len(b) {
				return unfinishedOK
			}
			if b[j] < 0x40 || b[j] > 0x7e {
				return false // not a well-formed sequence
			}
			i = j
		default:
			return false
		}
	}
	return true
}

// foldRedrawLines applies foldRedraws to each '\n'-separated line of s.
func foldRedrawLines(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = string(foldRedraws([]byte(l)))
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

// isProgressLine reports whether line, a whole line of build output
// after foldRedraws, looks like a line of a progress meter drawn with
// plain newlines. It is deliberately conservative: a line it does not
// recognize is ordinary output.
func isProgressLine(line string) bool {
	return wgetDotMeter.MatchString(line)
}
