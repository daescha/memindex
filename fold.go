package memindex

import (
	"slices"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Letters that NFKD leaves alone but glibc ASCII//TRANSLIT folds, plus separators NFKD inserts.
var translit = map[rune]string{
	'ß': "ss", 'ẞ': "ss", 'æ': "ae", 'Æ': "ae", 'œ': "oe", 'Œ': "oe", 'ø': "o", 'Ø': "o", 'ł': "l", 'Ł': "l",
	'đ': "d", 'Đ': "d", 'ð': "d", 'Ð': "d", 'ħ': "h", 'Ħ': "h", 'ŧ': "t", 'Ŧ': "t", 'þ': "th", 'Þ': "th",
	'ı': "i", '€': "eur", '⁄': "", '·': "",
}

// Fold is a Normalizer that lowercases, strips accents and ASCII punctuation, and transliterates like glibc.
func Fold(dst, src []byte) []byte {
	if !slices.ContainsFunc(src, func(c byte) bool { return c >= utf8.RuneSelf }) {
		for _, c := range src {
			dst = foldRune(dst, rune(c))
		}
		return dst
	}
	var it norm.Iter
	for it.Init(norm.NFKD, src); !it.Done(); {
		for seg := it.Next(); len(seg) > 0; {
			r, n := utf8.DecodeRune(seg)
			seg = seg[n:]
			dst = foldRune(dst, r)
		}
	}
	return dst
}

func foldRune(dst []byte, r rune) []byte {
	f, ok := translit[r]
	switch {
	case ok:
		dst = append(dst, f...)
	case r < utf8.RuneSelf:
		c := byte(r)
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			dst = append(dst, c)
		}
	case unicode.Is(unicode.Mn, r):
	default:
		dst = utf8.AppendRune(dst, unicode.ToLower(r))
	}
	return dst
}
