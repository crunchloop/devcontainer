package linebuf

import (
	"math/rand"
	"strings"
	"testing"
)

func TestFoldRedraws(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain line", "plain line"},
		{"", ""},
		{"50%\r100%", "100%"},
		{"\r 5%\r10%\r100%", "100%"},
		{"crlf line\r", "crlf line"},                 // "\r\n" ending, '\n' already cut
		{"redraw then crlf\r\r", "redraw then crlf"}, // trailing '\r's are not a redraw
		{"first\r\rsecond", "second"},
		{"only\r", "only"},
		{"\r", ""},
		// A blank state (wiping the meter) does not hide the one before.
		{"Downloading example 50%\r                    \r", "Downloading example 50%"},
		{"Downloading example 50%\r\x1b[K", "Downloading example 50%"},
		{"10%\r   \r\x1b[2K\r", "10%"},
		{"   \r  ", "  "},
		{"10%\r\x1b[Kdone", "\x1b[Kdone"},
		{"10%\r\x1b[", "\x1b["}, // not a whole escape sequence: shown
	}
	for _, c := range cases {
		if got := string(FoldRedraws([]byte(c.in))); got != c.want {
			t.Errorf("FoldRedraws(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCompactRedraws(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain", "plain"},
		{"", ""},
		{"10%\r20%", "20%"},
		{"10%\r", "10%\r"},     // may yet be "\r\n"
		{"10%\r\r\r", "10%\r"}, // one '\r' is as good as many
		{"a\rb\r", "b\r"},
		{"\r\r", "\r"},
		{"a\r\rb", "b"},
		// A blank last state keeps the state before it, and the blank
		// one, which more output may extend.
		{"10%\r20%\r   ", "20%\r   "},
		{"10%\r20%\r\x1b[K\r", "20%\r\x1b[K\r"},
		{"  \r   ", "   "},
	}
	for _, c := range cases {
		got := string(CompactRedraws([]byte(c.in)))
		if got != c.want {
			t.Errorf("CompactRedraws(%q) = %q, want %q", c.in, got, c.want)
		}
		// Compacting never changes the line's final state.
		if a, b := string(FoldRedraws([]byte(got))), string(FoldRedraws([]byte(c.in))); a != b {
			t.Errorf("CompactRedraws(%q): final state %q, want %q", c.in, a, b)
		}
	}
}

func TestIsProgressLine(t *testing.T) {
	meters := []string{
		// wget, default style.
		"     0K .......... .......... .......... .......... ..........  1% 1.20M 40s",
		"    50K .......... .......... .......... .......... .......... 50%  812K 1m2s",
		"   100K .......... .......... .......... ...                 100% 3.10M=0.6s",
		"   100K .......... ....                                      100% 3.10M=1m 2s",
		// Size unknown: no percentage or time left.
		"     0K .......... .......... .......... .......... .......... 1.20M",
		// Binary, mega and giga styles.
		"   384K ........ ........ ........ ........ ........ ........ 50% 12.0M 2s",
		" 32768K ........ ........ ........ ........ ........ ........ 50% 12.0M 2s",
		"  1024M ........ ........ ........ ........                   99%  101M 0s",
		// A row still being drawn.
		"     0K .......... ...",
	}
	for _, l := range meters {
		if !IsProgressLine(l) {
			t.Errorf("IsProgressLine(%q) = false, want true", l)
		}
	}
	ordinary := []string{
		"",
		"...",
		".......... ..........",
		"Reading package lists... Done",
		"Unpacking example-tool (1.2.3-1) ...",
		"(Reading database ... 100%",
		"Progress: 50%",
		"Downloading example.tar.gz 10K .......... done",
		"10K .......... of 20K",
		"Step 1/2 : RUN echo ..........",
		"100% [===============>] 1.2M",
		"1.2.3.4",
		"     0K",
		"     0K text .......... 10%",
		"    50K .......... .......... 50% 812K 1m2s and more",
		"version 2.0.1 ... 99% compatible",
	}
	for _, l := range ordinary {
		if IsProgressLine(l) {
			t.Errorf("IsProgressLine(%q) = true, want false", l)
		}
	}
}

// TestCompactRedraws_Incremental: compacting a tail after every byte
// appended, as the line buffers do, ends in the same final state as
// folding the whole line.
func TestCompactRedraws_Incremental(t *testing.T) {
	lines := []string{
		"(Reading database ... 5%\r(Reading database ... 50%\r(Reading database ... 100%\r",
		"Downloading example 50%\r\x1b[K\rDone 100%",
		"Downloading example 50%\r          \r\x1b[2K\r",
		"a\r   b\r",
		"10%\r\r\r20%\r \r  \r   ",
		"plain line, no redraws",
	}
	for _, l := range lines {
		var tail []byte
		for i := 0; i < len(l); i++ {
			tail = CompactRedraws(append(tail, l[i]))
		}
		if got, want := string(FoldRedraws(tail)), string(FoldRedraws([]byte(l))); got != want {
			t.Errorf("%q: compacted final state %q, want %q", l, got, want)
		}
	}
}

// TestCompactRedraws_Random: the incremental property above, over
// random lines built from the bytes that matter to folding.
func TestCompactRedraws_Random(t *testing.T) {
	const alphabet = "a1 \r\x1b[K;%"
	rng := rand.New(rand.NewSource(1))
	for n := 0; n < 50000; n++ {
		l := make([]byte, rng.Intn(16))
		for i := range l {
			l[i] = alphabet[rng.Intn(len(alphabet))]
		}
		var tail []byte
		for i := 0; i < len(l); {
			step := 1 + rng.Intn(3)
			if i+step > len(l) {
				step = len(l) - i
			}
			tail = CompactRedraws(append(tail, l[i:i+step]...))
			i += step
		}
		if got, want := string(FoldRedraws(tail)), string(FoldRedraws(l)); got != want {
			t.Fatalf("%q: compacted final state %q, want %q", l, got, want)
		}
	}
}

func TestDropBlankPrefix(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"     ", 3, "  "},
		{"  \x1b[2K  ", 3, "  "}, // whole escape sequences only
		{"  \x1b[2K  ", 2, "\x1b[2K  "},
		{"   \x1b[", 10, "\x1b["}, // unfinished: kept
		{"   \r", 10, "\r"},       // trailing '\r': kept
		{"\t\t", 0, "\t\t"},
	}
	for _, c := range cases {
		if got := string(dropBlankPrefix([]byte(c.in), c.n)); got != c.want {
			t.Errorf("dropBlankPrefix(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
	// An escape sequence too long to be real is not blank.
	if long := "\x1b[" + strings.Repeat("1", maxCSIParams+1); mayBeBlank([]byte(long)) || isBlank([]byte(long+"K")) {
		t.Errorf("over-long escape sequence counted as blank")
	}
}
