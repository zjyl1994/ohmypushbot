package telegram

import (
	"bytes"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// 使用 Pool 复用 Buffer，减少高频转换时的 GC 压力
var bufferPool = sync.Pool{
	New: func() interface{} {
		return new(bytes.Buffer)
	},
}

var (
	// 复用 Markdown 解析器，避免高频场景下的重复构造
	md = goldmark.New(goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.TaskList))
	// 预编译正则以提高检测性能
	tgFormatRegex = regexp.MustCompile(`\\[.!#\-+=\\*_\[\]()]|\|\|.*?\|\|`)
	// Telegram MarkdownV2 要求的转义映射
	tgEscaper = strings.NewReplacer(
		`\`, `\\`,
		"_", "\\_", "*", "\\*", "[", "\\[", "]", "\\]", "(", "\\(",
		")", "\\)", "~", "\\~", "`", "\\`", ">", "\\>", "#", "\\#",
		"+", "\\+", "-", "\\-", "=", "\\=", "|", "\\|", "{", "\\{",
		"}", "\\}", ".", "\\.", "!", "\\!",
	)
	codeEscaper = strings.NewReplacer("`", "\\`", `\`, `\\`)
	linkEscaper = strings.NewReplacer(`\`, `\\`, `)`, `\)`)
)

// SmartConvert preserves apparent native MarkdownV2. It returns an empty
// string when the source should be sent as plain text.
func SmartConvert(input string) string {
	source := []byte(input)
	doc := md.Parser().Parse(text.NewReader(source))
	if tgFormatRegex.MatchString(input) && hasNativeMarkup(doc, source) {
		return input
	}
	return renderMarkdown(doc, source)
}

func hasNativeMarkup(doc ast.Node, source []byte) bool {
	found := false
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.CodeSpan, *ast.CodeBlock, *ast.FencedCodeBlock:
			return ast.WalkSkipChildren, nil
		case *ast.Text:
			if tgFormatRegex.Match(n.Value(source)) {
				found = true
				return ast.WalkStop, nil
			}
		}
		return ast.WalkContinue, nil
	})
	return found
}

func convertMarkdown(input string) string {
	source := []byte(input)
	return renderMarkdown(md.Parser().Parse(text.NewReader(source)), source)
}

// nodeText collects a node's literal text without goldmark's deprecated
// Node.Text API. It mirrors the per-type Text implementations: containers
// concatenate their children and honor soft line breaks.
func nodeText(n ast.Node, source []byte) string {
	var buf strings.Builder
	switch n := n.(type) {
	case *ast.Text:
		buf.Write(n.Value(source))
	case *ast.String:
		buf.Write(n.Value)
	case *ast.RawHTML:
		buf.Write(n.Segments.Value(source))
	case *ast.HTMLBlock:
		buf.Write(n.Lines().Value(source))
		if n.HasClosure() {
			buf.Write(n.ClosureLine.Value(source))
		}
	case *ast.AutoLink:
		buf.Write(n.Label(source))
	default:
		for child := n.FirstChild(); child != nil; child = child.NextSibling() {
			buf.WriteString(nodeText(child, source))
			if soft, ok := child.(interface{ SoftLineBreak() bool }); ok && soft.SoftLineBreak() {
				buf.WriteByte('\n')
			}
		}
	}
	return buf.String()
}

func renderMarkdown(root ast.Node, source []byte) string {
	buf := bufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer bufferPool.Put(buf)

	unsupported := false
	_ = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		switch n := n.(type) {
		case *ast.Text:
			if entering {
				buf.WriteString(tgEscaper.Replace(string(util.UnescapePunctuations(n.Value(source)))))
				if n.SoftLineBreak() || n.HardLineBreak() {
					buf.WriteByte('\n')
				}
			}
		case *ast.String:
			if entering {
				buf.WriteString(tgEscaper.Replace(string(n.Value)))
			}
		case *extast.Strikethrough:
			if canWrapStyle(n, 0) {
				buf.WriteByte('~')
			}
		case *extast.TaskCheckBox:
			if entering {
				if n.IsChecked {
					buf.WriteString("☑ ")
				} else {
					buf.WriteString("☐ ")
				}
			}
		case *ast.Emphasis:
			if !canWrapStyle(n, n.Level) {
				break
			}
			if n.Level == 2 {
				buf.WriteByte('*')
			} else {
				buf.WriteByte('_')
			}
		case *ast.CodeSpan:
			if entering {
				buf.WriteByte('`')
				for child := n.FirstChild(); child != nil; child = child.NextSibling() {
					value := string(child.(*ast.Text).Value(source))
					if strings.HasSuffix(value, "\n") {
						value = strings.TrimSuffix(strings.TrimSuffix(value, "\n"), "\r") + " "
					}
					buf.WriteString(codeEscaper.Replace(value))
				}
				buf.WriteByte('`')
				return ast.WalkSkipChildren, nil
			}
		case *ast.Link:
			target, clickable := linkTarget(n.Destination)
			if clickable {
				if entering {
					buf.WriteByte('[')
				} else {
					buf.WriteString("](" + linkEscaper.Replace(target) + ")")
				}
			} else if !entering && target != "" {
				buf.WriteString(tgEscaper.Replace(" (" + target + ")"))
			}
		case *ast.AutoLink:
			if entering {
				target := string(n.URL(source))
				if n.AutoLinkType == ast.AutoLinkEmail && !strings.HasPrefix(target, "mailto:") {
					target = "mailto:" + target
				}
				buf.WriteString("[" + tgEscaper.Replace(string(n.Label(source))) + "](" + linkEscaper.Replace(target) + ")")
			}
		case *ast.Image:
			if entering {
				label := nodeText(n, source)
				if label == "" {
					label = string(n.Destination)
				}
				target, clickable := linkTarget(n.Destination)
				if clickable {
					buf.WriteString("[" + tgEscaper.Replace(label) + "](" + linkEscaper.Replace(target) + ")")
				} else {
					if label != target && target != "" {
						label += " (" + target + ")"
					}
					buf.WriteString(tgEscaper.Replace(label))
				}
				return ast.WalkSkipChildren, nil
			}
		case *ast.ThematicBreak:
			if entering {
				buf.WriteString("────────")
			}
		case *ast.RawHTML:
			if entering {
				buf.WriteString(tgEscaper.Replace(nodeText(n, source)))
			}
		case *ast.HTMLBlock:
			if entering {
				buf.WriteString(tgEscaper.Replace(strings.TrimRight(nodeText(n, source), "\r\n")))
			}
		case *ast.List, *ast.Blockquote, *extast.Table:
			if entering {
				var block string
				switch n := n.(type) {
				case *ast.List:
					block = renderList(n, source, "")
				case *ast.Blockquote:
					block = renderQuote(n, source, ">")
				case *extast.Table:
					block = renderTable(n, source)
				}
				if block == "" {
					unsupported = true
					return ast.WalkStop, nil
				}
				buf.WriteString(block)
				return ast.WalkSkipChildren, nil
			}
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			if entering {
				var lang string
				if fenced, ok := n.(*ast.FencedCodeBlock); ok {
					lang = string(fenced.Language(source))
				}
				buf.WriteString("```" + lang + "\n")
				for i := 0; i < n.Lines().Len(); i++ {
					line := n.Lines().At(i)
					buf.WriteString(codeEscaper.Replace(string(line.Value(source))))
				}
				if last := buf.Bytes(); last[len(last)-1] != '\n' {
					buf.WriteByte('\n')
				}
				buf.WriteString("```")
			}
		case *ast.Heading:
			if canWrapStyle(n, 2) {
				buf.WriteByte('*')
			}
		case *ast.Document, *ast.Paragraph, *ast.TextBlock:
		default:
			// Preserve the source when an unsupported node would lose content.
			unsupported = true
			return ast.WalkStop, nil
		}

		if !entering && n != root && n.Type() == ast.TypeBlock && n.NextSibling() != nil {
			buf.WriteString("\n\n")
		}
		return ast.WalkContinue, nil
	})
	if unsupported {
		return ""
	}
	return buf.String()
}

// Telegram code may not be contained in an emphasis or strikethrough entity.
// Skip redundant nesting of the same delimiter, including bold text in a heading.
func canWrapStyle(node ast.Node, level int) bool {
	for parent := node.Parent(); parent != nil && parent.Type() == ast.TypeInline; parent = parent.Parent() {
		if emphasis, ok := parent.(*ast.Emphasis); ok && emphasis.Level == level {
			return false
		}
		if _, ok := parent.(*extast.Strikethrough); ok && level == 0 {
			return false
		}
	}
	blocked := false
	_ = ast.Walk(node, func(child ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering || child == node {
			return ast.WalkContinue, nil
		}
		switch child := child.(type) {
		case *ast.CodeSpan:
			blocked = true
		case *ast.Emphasis:
			_, heading := node.(*ast.Heading)
			blocked = heading && child.Level == level
		}
		if blocked {
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	return !blocked
}

func linkTarget(destination []byte) (string, bool) {
	raw := string(util.UnescapePunctuations(destination))
	escaped := string(util.URLEscape(destination, true))
	u, err := url.Parse(escaped)
	if err == nil {
		switch strings.ToLower(u.Scheme) {
		case "http", "https":
			if u.Hostname() != "" {
				return escaped, true
			}
		case "mailto", "tg":
			return escaped, true
		}
	}
	return raw, false
}
