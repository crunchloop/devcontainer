package linebuf

import (
	"reflect"
	"strings"
	"testing"
)

type line struct {
	text     string
	progress bool
}

func split(writes ...string) []line {
	var got []line
	s := NewSplitter(func(l string, p bool) { got = append(got, line{l, p}) })
	for _, w := range writes {
		if n, err := s.Write([]byte(w)); n != len(w) || err != nil {
			panic("short write")
		}
	}
	s.Flush()
	return got
}

func TestSplitter(t *testing.T) {
	long := strings.Repeat("y", MaxLineBytes+10)
	cases := []struct {
		name   string
		writes []string
		want   []line
	}{
		{"whole lines", []string{"a\nb\n"}, []line{{"a", false}, {"b", false}}},
		{"joins partial lines", []string{"par", "tial\nnext"}, []line{{"partial", false}, {"next", false}}},
		{"drops empty lines", []string{"\n\na\n\r\n"}, []line{{"a", false}}},
		{"folds redraws", []string{"10%\r", "50%\r100%\r", "\n"}, []line{{"100%", false}}},
		{"crlf split across writes", []string{"done\r", "\n"}, []line{{"done", false}}},
		{"flags meters", []string{"     0K .......... .......... 50% 1.00M 0s\n"}, []line{{"     0K .......... .......... 50% 1.00M 0s", true}}},
		{"caps lines", []string{long + "\n" + long}, []line{
			{long[:MaxLineBytes], false}, {long[MaxLineBytes:], false},
			{long[:MaxLineBytes], false}, {long[MaxLineBytes:], false},
		}},
	}
	for _, c := range cases {
		if got := split(c.writes...); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestSplitter_ByteAtATime: output written a byte at a time splits as
// it does written whole, and a redraw that never ends the line keeps
// the buffer bounded.
func TestSplitter_ByteAtATime(t *testing.T) {
	out := "Building example\r\n10%\r50%\r100%\n" + strings.Repeat("\rwaiting ...", 5000) + "\rready"
	var got []line
	s := NewSplitter(func(l string, p bool) { got = append(got, line{l, p}) })
	for i := 0; i < len(out); i++ {
		_, _ = s.Write([]byte{out[i]})
		if len(s.buf) > MaxTailBytes {
			t.Fatalf("after byte %d: buffer %d bytes, want at most %d", i, len(s.buf), MaxTailBytes)
		}
	}
	s.Flush()
	if want := split(out); !reflect.DeepEqual(got, want) {
		t.Errorf("byte at a time: got %+v, want %+v", got, want)
	}
	if want := []line{{"Building example", false}, {"100%", false}, {"ready", false}}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}
