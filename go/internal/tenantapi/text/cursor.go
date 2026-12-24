package text

import (
	"encoding/base64"
	"errors"
	"unicode/utf8"
)

// ErrMalformedCursor is returned by DecodeCursor and ListDocuments for a
// token Python's decode_cursor refuses. The API answers it with 400
// "malformed pagination cursor" and never echoes the token.
var ErrMalformedCursor = errors.New("text: malformed pagination cursor")

// EncodeCursor is ragstack.documents.encode_cursor: the URL-safe base64 of
// the doc_id's UTF-8 bytes, padded. A cursor Python issued decodes here and
// the reverse, so a client can page across a switch.
func EncodeCursor(docID string) string {
	return base64.URLEncoding.EncodeToString([]byte(docID))
}

// DecodeCursor is ragstack.documents.decode_cursor
// (python/ragstack/documents.py:71), which is
// base64.urlsafe_b64decode(cursor.encode("ascii")).decode("utf-8"): the
// WHOLE token must be ASCII, since str.encode("ascii") runs before any
// decoding (so a non-ASCII byte after the closing pad, which a2b_base64
// would never read, is still refused); '-' and '_' are read as '+' and '/', and both
// alphabets are accepted; then binascii.a2b_base64 in its NON-strict mode,
// ported statement by statement, which skips characters outside the
// alphabet, ignores a pad before two data characters of a quad, stops at the
// first complete pad, and refuses one dangling character or a quad without
// its padding; finally the bytes must be valid UTF-8.
func DecodeCursor(token string) (string, error) {
	// str.encode("ascii") over the whole token, before a2b_base64 runs.
	for i := 0; i < len(token); i++ {
		if token[i] >= utf8.RuneSelf {
			return "", ErrMalformedCursor
		}
	}
	out := make([]byte, 0, len(token)*3/4+3)
	quadPos := 0
	var left byte
	pads := 0
	for i := 0; i < len(token); i++ {
		c := token[i]
		if c == '=' {
			pads++
			if quadPos >= 2 && quadPos+pads >= 4 {
				goto done
			}
			continue
		}
		v, ok := b64Value(c)
		if !ok {
			continue
		}
		pads = 0
		switch quadPos {
		case 0:
			quadPos, left = 1, v
		case 1:
			quadPos = 2
			out = append(out, left<<2|v>>4)
			left = v & 0x0f
		case 2:
			quadPos = 3
			out = append(out, left<<4|v>>2)
			left = v & 0x03
		case 3:
			quadPos = 0
			out = append(out, left<<6|v)
			left = 0
		}
	}
	if quadPos != 0 {
		return "", ErrMalformedCursor
	}
done:
	if !utf8.Valid(out) {
		return "", ErrMalformedCursor
	}
	return string(out), nil
}

// b64Value maps one character of either base64 alphabet (urlsafe_b64decode
// translates '-' → '+' and '_' → '/' before decoding, so both count).
func b64Value(c byte) (byte, bool) {
	switch {
	case 'A' <= c && c <= 'Z':
		return c - 'A', true
	case 'a' <= c && c <= 'z':
		return c - 'a' + 26, true
	case '0' <= c && c <= '9':
		return c - '0' + 52, true
	case c == '+' || c == '-':
		return 62, true
	case c == '/' || c == '_':
		return 63, true
	}
	return 0, false
}
