package telegram

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// FormatJSON prepares a plain-text preview and a MarkdownV2 code block.
func FormatJSON(body []byte) (plain, formatted string, ok bool) {
	if !utf8.Valid(body) {
		return "", "", false
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, body); err != nil {
		return "", "", false
	}
	plain = indentJSONPreview(compact.String())
	return plain, "```json\n" + codeEscaper.Replace(plain) + "\n```", true
}

const (
	jsonPreviewUnits = 3000
	jsonPreviewEnd   = "\n… (JSON truncated)"
)

// indentJSONPreview adds whitespace only outside strings in validated,
// compact JSON. The output budget bounds indentation even for deeply nested input.
func indentJSONPreview(compact string) string {
	remaining := jsonPreviewUnits
	var out strings.Builder
	write := func(ch rune) bool {
		units := utf16Units(ch)
		if units > remaining {
			return false
		}
		out.WriteRune(ch)
		remaining -= units
		return true
	}
	newline := func(depth int) bool {
		spaces := depth * 2
		if spaces+1 > remaining {
			return false
		}
		out.WriteByte('\n')
		out.WriteString(strings.Repeat(" ", spaces))
		remaining -= spaces + 1
		return true
	}

	depth := 0
	inString, escaped := false, false
	for i, ch := range compact {
		if inString {
			if !write(ch) {
				return truncatedJSONPreview(out.String(), remaining)
			}
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}

		if ch == '}' || ch == ']' {
			depth--
			if compact[i-1] != '{' && compact[i-1] != '[' && !newline(depth) {
				return truncatedJSONPreview(out.String(), remaining)
			}
		}
		if !write(ch) {
			return truncatedJSONPreview(out.String(), remaining)
		}
		switch ch {
		case '"':
			inString = true
		case '{', '[':
			depth++
			next := compact[i+1]
			if next != '}' && next != ']' && !newline(depth) {
				return truncatedJSONPreview(out.String(), remaining)
			}
		case ',':
			if !newline(depth) {
				return truncatedJSONPreview(out.String(), remaining)
			}
		case ':':
			if !write(' ') {
				return truncatedJSONPreview(out.String(), remaining)
			}
		}
	}
	return out.String()
}

func truncatedJSONPreview(preview string, remaining int) string {
	suffixUnits := utf8.RuneCountInString(jsonPreviewEnd)
	for remaining < suffixUnits {
		ch, size := utf8.DecodeLastRuneInString(preview)
		preview = preview[:len(preview)-size]
		remaining += utf16Units(ch)
	}
	return strings.TrimRight(preview, " \n") + jsonPreviewEnd
}
