package process

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func TestStreamSplitsLinesLikeATerminal(t *testing.T) {
	for input, want := range map[string][]string{
		"one\ntwo\r\n\nlast":                      {"one", "two", "", "last"},
		"layer 1/3\rlayer 2/3\rlayer 3/3\r\nok\n": {"layer 3/3", "ok"},
		"layer 1/3\rlayer 2/3\r":                  {"layer 2/3"},
		"":                                        nil,
	} {
		var got []string
		if err := Stream(strings.NewReader(input), func(line string) error { got = append(got, line); return nil }); err != nil || !slices.Equal(got, want) {
			t.Errorf("%q = %q, %v; want %q", input, got, err, want)
		}
	}
}

func TestStreamKeepsReadingAfterAnOversizedLine(t *testing.T) {
	input := strings.Repeat("x", maxStreamLine+5) + "\n" + strings.Repeat("progress\r", maxStreamLine/4) + "\nready\n"
	var got []string
	if err := Stream(strings.NewReader(input), func(line string) error { got = append(got, line); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !strings.HasSuffix(got[0], "x [truncated 5 bytes]") || got[1] != "progress" || got[2] != "ready" {
		t.Fatalf("got %d lines", len(got))
	}
}

func TestStreamReportsReadErrors(t *testing.T) {
	failure := errors.New("pipe failed")
	if err := Stream(iotest.ErrReader(failure), func(string) error { return nil }); !errors.Is(err, failure) {
		t.Fatalf("error = %v", err)
	}
}
