package docker

import (
	"slices"
	"strings"
	"testing"
)

func TestLineWriterSplitsOutputIntoLines(t *testing.T) {
	var got []string
	w := &lineWriter{emit: func(s string) { got = append(got, s) }}
	for _, chunk := range []string{"one\ntw", "o\r\n\n", "last"} {
		if n, err := w.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	w.flush()
	if want := []string{"one", "two", "last"}; !slices.Equal(got, want) {
		t.Fatalf("lines = %q, want %q", got, want)
	}

	got = nil
	_, _ = w.Write([]byte(strings.Repeat("x", maxFollowLine+5)))
	w.flush()
	if len(got) != 2 || len(got[0]) != maxFollowLine || len(got[1]) != 5 {
		t.Fatalf("a long line was split into %d parts", len(got))
	}
}
