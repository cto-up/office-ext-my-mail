package main

import (
	"strings"
	"unicode"
)

// clean leaves out what a reader cannot see and a stranger could use: control
// characters, marks that turn the direction of a text, and hidden letters.
func clean(s string) string {
	s = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(strings.ToValidUTF8(s, "\uFFFD"))
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n', r == '\t':
			return r
		case unicode.IsControl(r), unicode.Is(hidden, r):
			return -1
		}
		return r
	}, s)
}

// hidden keeps the joiners that emojis and some languages need.
var hidden = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x00AD, Hi: 0x00AD, Stride: 1}, {Lo: 0x034F, Hi: 0x034F, Stride: 1}, {Lo: 0x061C, Hi: 0x061C, Stride: 1}, {Lo: 0x200B, Hi: 0x200B, Stride: 1},
		{Lo: 0x200E, Hi: 0x200F, Stride: 1}, {Lo: 0x2028, Hi: 0x202E, Stride: 1}, {Lo: 0x2060, Hi: 0x206F, Stride: 1},
		{Lo: 0xFEFF, Hi: 0xFEFF, Stride: 1},
	},
	R32:         []unicode.Range32{{Lo: 0xE0000, Hi: 0xE007F, Stride: 1}},
	LatinOffset: 1,
}

func oneLine(s string, limit int) string {
	return cut(strings.Join(strings.Fields(clean(s)), " "), limit)
}

// cut keeps limit characters at most, the last one "…" when some are left out:
// for what is shown, never for what is saved.
func cut(s string, limit int) string {
	n, at := 0, len(s)
	for i := range s {
		if n == limit-1 {
			at = i
		}
		if n++; n > limit {
			return strings.TrimRight(s[:at], " \n") + "…"
		}
	}
	return s
}

// plain is a text as it was typed, less what no keyboard types.
func plain(s string) string {
	s = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(strings.ToValidUTF8(s, "\uFFFD"))
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}
