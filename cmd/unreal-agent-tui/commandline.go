package main

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// splitCommandArgs splits a slash-command tail on whitespace outside quotes.
// Single quotes are literal. A double-quoted span keeps spaces and treats \\
// and \" as escapes. An unclosed quote is an error so the command is not run
// with a truncated path.
func splitCommandArgs(s string) ([]string, error) {
	var args []string
	var b strings.Builder
	inArg := false
	var quote rune
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if quote == '\'' {
			if r == '\'' {
				quote = 0
			} else {
				b.WriteRune(r)
			}
			i += size
			continue
		}
		if quote == '"' {
			if r == '\\' {
				next, nextSize := utf8.DecodeRuneInString(s[i+size:])
				if next == '\\' || next == '"' {
					b.WriteRune(next)
					i += size + nextSize
					continue
				}
			}
			if r == '"' {
				quote = 0
			} else {
				b.WriteRune(r)
			}
			i += size
			continue
		}
		switch {
		case unicode.IsSpace(r):
			if inArg {
				args = append(args, b.String())
				b.Reset()
				inArg = false
			}
		case r == '\'' || r == '"':
			inArg = true
			quote = r
		default:
			inArg = true
			b.WriteRune(r)
		}
		i += size
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in command arguments; close the quote so the value stays one argument")
	}
	if inArg {
		args = append(args, b.String())
	}
	return args, nil
}
