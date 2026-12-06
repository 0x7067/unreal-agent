package main

import (
	"slices"
	"strings"
	"testing"
)

func TestSplitCommandArgsKeepsQuotedWords(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{in: "--workspace '/work tree'", want: []string{"--workspace", "/work tree"}},
		{in: `--workspace "/work tree"`, want: []string{"--workspace", "/work tree"}},
		{in: "--out=/tmp/other", want: []string{"--out=/tmp/other"}},
		{in: `cancel "missing node"`, want: []string{"cancel", "missing node"}},
		{in: "pause", want: []string{"pause"}},
		{in: "   ", want: nil},
	}
	for _, test := range tests {
		got, err := splitCommandArgs(test.in)
		if err != nil {
			t.Fatalf("split %q: %v", test.in, err)
		}
		if !slices.Equal(got, test.want) {
			t.Fatalf("split %q = %#v, want %#v", test.in, got, test.want)
		}
	}
}

func TestSplitCommandArgsRejectsAnOpenQuote(t *testing.T) {
	if _, err := splitCommandArgs("--workspace '/work tree"); err == nil || !strings.Contains(err.Error(), "unterminated") {
		t.Fatalf("open quote error = %v", err)
	}
}
