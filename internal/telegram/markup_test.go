package telegram

import (
	"strings"
	"testing"
)

func TestSmartConvert(t *testing.T) {
	for _, test := range []struct {
		name, input, want string
	}{
		{"ordinary text escapes special characters and backslashes", `A.B! C:\work`, `A\.B\! C:\\work`},
		{"heading and line breaks", "# Title\n\nFirst\nSecond", "*Title*\n\nFirst\nSecond"},
		{"inline code uses its own escape rules", "`a.b! C:\\work`", "`a.b! C:\\\\work`"},
		{"code punctuation escape is literal", "`a\\.b`", "`a\\\\.b`"},
		{"fenced code uses its own escape rules", "```go\na.b!\n```", "```go\na.b!\n```"},
		{"link escapes closing parenthesis in the destination", "[a.b](https://example.org/a(b))", `[a\.b](https://example.org/a(b\))`},
		{"native markdown is preserved", `||spoiler|| and literal\.`, `||spoiler|| and literal\.`},
		{"bullet list structure", "- first\n- second", "• first\n• second"},
		{"relative links preserve destination as text", "**Go** [docs](/manual)", `*Go* docs \(/manual\)`},
		{"mixed document keeps block separators", "# Title\n\n- **first**\n- second\n\n> Last", "*Title*\n\n• *first*\n• second\n\n> Last"},
		{"literal html", "<div>content</div>", `<div\>content</div\>`},
		{"html block keeps its own lines", "<div>\ncontent\n</div>\n\nafter", "<div\\>\ncontent\n</div\\>\n\nafter"},
		{"ordered nested and task lists", "3. first\n   - [x] child\n4. **second**", "3\\. first\n  • ☑ child\n4\\. *second*"},
		{"quote paragraphs", "> First\n>\n> **Second**", "> First\n>\n> *Second*"},
		{"nested quotes", "> Outer\n> > Inner", "> Outer\n>\n> │ Inner"},
		{"table aligns CJK columns", "| 名称 | 状态 |\n| --- | --- |\n| A | ok |", "```\n名称 | 状态\n-----------\nA    | ok\n```"},
		{"strikethrough", "before ~~old~~ after", "before ~old~ after"},
		{"heading preserves inline code", "# Run `a.b`", "Run `a.b`"},
		{"heading with bold text avoids duplicate delimiters", "# **Start** here", "*Start* here"},
		{"image keeps its label and link", "![diagram](https://example.org/image.png)", "[diagram](https://example.org/image.png)"},
		{"autolink remains clickable", "<https://example.org>", "[https://example\\.org](https://example.org)"},
		{"autolink inside a table", "| Name | Link |\n| --- | --- |\n| docs | <https://example.org> |", "```\nName | Link\n--------------------------\ndocs | https://example.org\n```"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := SmartConvert(test.input); got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestTableKeepsDestinationsWithoutExcessivePadding(t *testing.T) {
	text := "| Value | Link |\n| --- | --- |\n| " + strings.Repeat("x", 500) + " | [docs](https://example.org) |\n" +
		strings.Repeat("| short | yes |\n", 20)
	got := SmartConvert(text)
	if !strings.HasPrefix(got, "```\n") || !strings.HasSuffix(got, "\n```") ||
		!strings.Contains(got, "docs (https://example.org)") ||
		strings.Count(got, "short | yes") != 20 || len(got) > maxPlainTextUnits {
		t.Fatalf("table lost content or exceeded the size budget: %q", got)
	}
}
