package telegram

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

func TestFormatJSONPreservesOrderAndValues(t *testing.T) {
	for _, tt := range []struct {
		name, source string
	}{
		{name: "nested document", source: ` {"z":[1,{"x":true,"y":null},{}],"a":[]} `},
		{name: "integer precision, duplicate keys and escapes", source: `{"id":9007199254740993,"id":-1,"text":"line\n \"quoted\" \\ marker } [ ,"}`},
		{name: "top-level string", source: `"hello, 世界 😀"`},
		{name: "top-level scalar", source: `false`},
		{name: "numeric exponent", source: `1.2e+10`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var want bytes.Buffer
			if err := json.Indent(&want, []byte(strings.TrimSpace(tt.source)), "", "  "); err != nil {
				t.Fatal(err)
			}
			plain, rendered, ok := FormatJSON([]byte(tt.source))
			if !ok || plain != want.String() || !json.Valid([]byte(plain)) {
				t.Fatalf("got %q, want %q", plain, want.String())
			}
			if rendered != "```json\n"+codeEscaper.Replace(plain)+"\n```" {
				t.Fatalf("unexpected Telegram markup: %q", rendered)
			}
		})
	}
}

func TestFormatJSONEscapesCodeFenceFromBody(t *testing.T) {
	input, err := json.Marshal([]string{"```", `back\slash`})
	if err != nil {
		t.Fatal(err)
	}
	_, markup, ok := FormatJSON(input)
	if !ok || strings.Count(markup, "```") != 2 || !strings.Contains(markup, "\\`\\`\\`") {
		t.Fatalf("unexpected JSON code block: %q", markup)
	}
}

func TestFormatJSONBoundsPreview(t *testing.T) {
	for _, tt := range []struct{ name, source string }{
		{name: "deep nesting", source: strings.Repeat("[", 1000) + "0" + strings.Repeat("]", 1000)},
		{name: "long Unicode value", source: `{"text":"` + strings.Repeat("😀", 3000) + `"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plain, rendered, ok := FormatJSON([]byte(tt.source))
			if !ok || !strings.HasSuffix(plain, jsonPreviewEnd) || len(utf16.Encode([]rune(plain))) > jsonPreviewUnits {
				t.Fatalf("preview did not stay in the size limit: ok=%t units=%d", ok, len(utf16.Encode([]rune(plain))))
			}
			if !strings.HasSuffix(rendered, "\n```") {
				t.Fatal("rendered preview lacks a closing fence")
			}
		})
	}
}

func FuzzFormatJSON(f *testing.F) {
	for _, seed := range []string{`{"a":[[],{},0,1.0e+2]}`, ` ["你好", "😀", "\\", "\""] `, `null`, `{"missing":`} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, source string) {
		if len(source) > 64*1024 {
			t.Skip()
		}
		plain, _, ok := FormatJSON([]byte(source))
		if want := utf8.ValidString(source) && json.Valid([]byte(source)); ok != want {
			t.Fatalf("accepted=%t, want %t", ok, want)
		}
		if !ok {
			return
		}
		if len(utf16.Encode([]rune(plain))) > jsonPreviewUnits {
			t.Fatal("preview exceeded its output budget")
		}
		if strings.HasSuffix(plain, jsonPreviewEnd) {
			return
		}
		var want bytes.Buffer
		if err := json.Indent(&want, []byte(strings.Trim(source, " \r\n\t")), "", "  "); err != nil || plain != want.String() {
			t.Fatalf("preview differed from json.Indent: %q, %v", plain, err)
		}
	})
}
