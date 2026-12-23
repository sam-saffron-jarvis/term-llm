// Package debugtext formats text and JSON for bounded proxy capture previews.
package debugtext

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Finish keeps terminal diagnostics visible even if the transcript has already filled
// the page. Tiny limits may only allow a prefix of the diagnostic itself.
func Finish(content, note string, limit int) string {
	if len(content)+len(note) <= limit {
		return content + note
	}
	if len(note) >= limit {
		return clipUTF8(note, limit)
	}
	return clipUTF8(content, limit-len(note)-1) + "\n" + note
}

func clipUTF8(s string, n int) string {
	if n >= len(s) {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Format pretty-prints small, shallow JSON messages and escapes control characters.
func Format(data []byte) string {
	// Bound the input and nesting before json.Indent: indentation can amplify
	// otherwise small, deeply nested JSON. Larger inputs remain readable text.
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && len(trimmed) <= 8<<10 && (trimmed[0] == '{' || trimmed[0] == '[') && shallowJSON(trimmed) {
		var pretty bytes.Buffer
		if json.Indent(&pretty, trimmed, "", "  ") == nil {
			return Readable(pretty.Bytes())
		}
	}
	return Readable(data)
}

func shallowJSON(data []byte) bool {
	var quoted, escaped bool
	depth := 0
	for _, b := range data {
		if quoted {
			if escaped {
				escaped = false
			} else if b == '\\' {
				escaped = true
			} else if b == '"' {
				quoted = false
			}
			continue
		}
		switch b {
		case '"':
			quoted = true
		case '{', '[':
			depth++
			if depth > 16 {
				return false
			}
		case '}', ']':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0 && !quoted
}

// Readable keeps line breaks and tabs, but shows nonprinting characters (including
// terminal escapes and directional controls) literally instead of emitting them.
func Readable(data []byte) string {
	var text strings.Builder
	for _, r := range string(data) {
		if r == '\n' || r == '\t' || unicode.IsPrint(r) {
			text.WriteRune(r)
		} else {
			quoted := strconv.QuoteRune(r)
			text.WriteString(quoted[1 : len(quoted)-1])
		}
	}
	return text.String()
}
