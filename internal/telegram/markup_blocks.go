package telegram

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/yuin/goldmark/ast"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/util"
	"golang.org/x/text/width"
)

func renderList(list *ast.List, source []byte, indent string) string {
	var out strings.Builder
	number := list.Start
	for item := list.FirstChild(); item != nil; item = item.NextSibling() {
		if item != list.FirstChild() {
			out.WriteByte('\n')
			if !list.IsTight {
				out.WriteByte('\n')
			}
		}
		marker := "• "
		if list.IsOrdered() {
			marker = strconv.Itoa(number) + `\. `
			number++
		}
		out.WriteString(indent + marker)
		for block := item.FirstChild(); block != nil; block = block.NextSibling() {
			if nested, ok := block.(*ast.List); ok {
				out.WriteByte('\n')
				blockText := renderList(nested, source, indent+"  ")
				if blockText == "" {
					return ""
				}
				out.WriteString(blockText)
				continue
			}
			blockText := renderMarkdown(block, source)
			if blockText == "" {
				return ""
			}
			if strings.HasPrefix(blockText, "```") {
				// Leave the code fence and the contents of the code block intact.
				out.WriteByte('\n')
				out.WriteString(blockText)
				continue
			}
			if block != item.FirstChild() {
				out.WriteString("\n" + indent + "  ")
			}
			out.WriteString(strings.ReplaceAll(blockText, "\n", "\n"+indent+"  "))
		}
	}
	return out.String()
}

func renderQuote(quote *ast.Blockquote, source []byte, prefix string) string {
	var out strings.Builder
	previousQuoted := false
	for block := quote.FirstChild(); block != nil; block = block.NextSibling() {
		var rendered string
		if nested, ok := block.(*ast.Blockquote); ok {
			rendered = renderQuote(nested, source, prefix+" │")
		} else {
			rendered = renderMarkdown(block, source)
			if rendered == "" {
				return ""
			}
			// Telegram's preformatted block cannot nest inside a blockquote.
			if !strings.HasPrefix(rendered, "```") {
				rendered = prefix + " " + strings.ReplaceAll(rendered, "\n", "\n"+prefix+" ")
			}
		}
		if rendered == "" {
			return ""
		}
		quoted := strings.HasPrefix(rendered, ">")
		if block != quote.FirstChild() {
			if previousQuoted && quoted {
				out.WriteString("\n" + prefix + "\n")
			} else {
				out.WriteString("\n\n")
			}
		}
		out.WriteString(rendered)
		previousQuoted = quoted
	}
	return out.String()
}

func renderTable(table *extast.Table, source []byte) string {
	columns := len(table.Alignments)
	if columns == 0 || table.FirstChild() == nil {
		return ""
	}

	var rows [][]string
	spaces := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\t", "    ")
	widths := make([]int, columns)
	for row := table.FirstChild(); row != nil; row = row.NextSibling() {
		values := make([]string, columns)
		for cell, i := row.FirstChild(), 0; cell != nil && i < columns; cell, i = cell.NextSibling(), i+1 {
			value := tableCellText(cell, source)
			values[i] = strings.TrimSpace(spaces.Replace(value))
			widths[i] = max(widths[i], tableWidth(values[i]))
		}
		rows = append(rows, values)
	}

	rowWidth := 3 * (columns - 1)
	for _, width := range widths {
		rowWidth += width
	}
	const fenceLength = 7
	roomForAlignment := (rowWidth+1)*(len(rows)+1)+fenceLength <= maxPlainTextUnits

	var out strings.Builder
	out.WriteString("```\n")
	for index, row := range rows {
		for i, cell := range row {
			if i != 0 {
				out.WriteString(" | ")
			}
			missing := 0
			if roomForAlignment {
				missing = widths[i] - tableWidth(cell)
			}
			left := 0
			switch table.Alignments[i] {
			case extast.AlignRight:
				left = missing
			case extast.AlignCenter:
				left = missing / 2
			}
			out.WriteString(strings.Repeat(" ", left) + codeEscaper.Replace(cell))
			if i != len(row)-1 {
				out.WriteString(strings.Repeat(" ", missing-left))
			}
		}
		out.WriteByte('\n')
		if index == 0 && roomForAlignment && rowWidth > 0 {
			out.WriteString(strings.Repeat("-", rowWidth) + "\n")
		}
	}
	out.WriteString("```")
	return out.String()
}

// A code block cannot contain clickable links, so include destinations as text.
func tableCellText(cell ast.Node, source []byte) string {
	var out strings.Builder
	_ = ast.Walk(cell, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		switch n := node.(type) {
		case *ast.Text:
			if entering {
				out.Write(util.UnescapePunctuations(n.Value(source)))
			}
		case *ast.CodeSpan, *ast.AutoLink, *ast.RawHTML:
			if entering {
				out.WriteString(nodeText(node, source))
				return ast.WalkSkipChildren, nil
			}
		case *ast.Link:
			if !entering {
				writeTableDestination(&out, n.Destination, []byte(nodeText(n, source)))
			}
		case *ast.Image:
			if !entering {
				writeTableDestination(&out, n.Destination, []byte(nodeText(n, source)))
			}
		}
		return ast.WalkContinue, nil
	})
	return out.String()
}

func writeTableDestination(out *strings.Builder, destination, label []byte) {
	target := string(util.UnescapePunctuations(destination))
	if target == "" || target == string(label) {
		return
	}
	if len(label) == 0 {
		out.WriteString(target)
		return
	}
	out.WriteString(" (" + target + ")")
}

func tableWidth(text string) int {
	var columns int
	for _, r := range text {
		kind := width.LookupRune(r).Kind()
		switch {
		case unicode.IsMark(r), r == '\u200d':
		case kind == width.EastAsianWide, kind == width.EastAsianFullwidth:
			columns += 2
		default:
			columns++
		}
	}
	return columns
}
