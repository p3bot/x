package docindex

import (
	"strings"

	"github.com/p3bot/x/doc/docformat"
)

// title returns the title of a document in a store of the syntax, or "" for one
// that has none, as every plain document does.
func title(syntax docformat.Syntax, body string) string {
	if syntax != docformat.SyntaxMarkdown {
		return ""
	}
	return markdownTitle(body)
}

// markdownTitle returns the text of the first level-one heading in a markdown body, ATX
// or setext, as written, or "". Fenced and indented code, HTML comments, and a
// leading front matter block hold no heading, and a line that continues the
// paragraph of a quote or list item is never part of a setext one. Only one
// quote or list marker is read from a line.
func markdownTitle(body string) string {
	lines := strings.Split(strings.TrimPrefix(body, "\ufeff"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t\r")
	}
	lines = skipFrontMatter(lines)

	var paragraph []string
	var fence string
	var holder block   // the quote or list item holding fence
	contained := false // in the paragraph of a quote or list item
	comment := false
	for _, line := range lines {
		if fence != "" {
			column, text, inside := holder.contents(line)
			if inside {
				if column <= 3 && strings.HasPrefix(text, fence) && strings.Trim(text, fence[:1]) == "" {
					fence = ""
				}
				continue
			}
			// A code block ends with what holds it, and this line follows it.
			fence = ""
		}
		text := strings.TrimLeft(line, " ")
		indented := len(line)-len(text) > 3 || strings.HasPrefix(text, "\t")
		switch {
		case comment:
			comment = !strings.Contains(text, "-->")
			continue
		case text == "":
			paragraph, contained = nil, false
			continue
		case indented:
			// An indented line continues a paragraph, and is code elsewhere.
			if paragraph != nil {
				paragraph = append(paragraph, strings.TrimLeft(text, " \t"))
			}
			continue
		}
		opened, column, inner, marked := marker(line)
		switch {
		case openingFence(text) != "":
			fence, holder, paragraph, contained = openingFence(text), block{}, nil, false
		case marked && column <= 3 && openingFence(inner) != "":
			fence, holder, paragraph, contained = openingFence(inner), opened, nil, false
		case strings.HasPrefix(text, "<!--"):
			comment, paragraph, contained = !strings.Contains(text, "-->"), nil, false
		case text == "#" || strings.HasPrefix(text, "# ") || strings.HasPrefix(text, "#\t"):
			return headingText(text[1:])
		case paragraph != nil && strings.Trim(text, "=") == "":
			return strings.Join(paragraph, " ")
		case startsBlock(text):
			paragraph, contained = nil, marked && startsParagraph(column, inner)
		case !contained:
			paragraph = append(paragraph, text)
		}
	}
	return ""
}

func skipFrontMatter(lines []string) []string {
	if len(lines) == 0 || lines[0] != "---" {
		return lines
	}
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" || lines[i] == "..." {
			return lines[i+1:]
		}
	}
	return lines
}

// openingFence returns the run of backticks or tildes that opens a code block.
func openingFence(text string) string {
	for _, mark := range []string{"`", "~"} {
		rest := strings.TrimLeft(text, mark)
		if n := len(text) - len(rest); n >= 3 && (mark == "~" || !strings.Contains(rest, mark)) {
			return text[:n]
		}
	}
	return ""
}

// block is the quote or list item holding a fence; the zero value is neither.
type block struct {
	quote bool
	// column is where a list item's content starts, and 0 outside one.
	column int
}

// contents returns line's text and the column it starts in as seen inside b,
// and false when line ends b.
func (b block) contents(line string) (int, string, bool) {
	if b.quote {
		inner, ok := quoted(line)
		column, text := indent(0, inner)
		return column, text, ok
	}
	column, text := indent(0, line)
	// A blank line does not end a list item.
	if text == "" {
		return 0, "", true
	}
	return column - b.column, text, column >= b.column
}

// marker reads the quote or list marker line starts with, returning what it
// opens, then the text after it and the column that text starts in.
func marker(line string) (block, int, string, bool) {
	if inner, ok := quoted(line); ok {
		column, text := indent(0, inner)
		return block{quote: true}, column, text, true
	}
	lead, text := indent(0, line)
	width := listMarker(text)
	if lead > 3 || width == 0 || thematicBreak(text) {
		return block{}, 0, "", false
	}
	after := lead + width
	column, rest := indent(after, text[width:])
	// An empty item, or one opening with indented code, has its content one
	// column after the marker.
	if rest == "" || column-after > 4 {
		return block{column: after + 1}, column - after - 1, rest, true
	}
	return block{column: column}, 0, rest, true
}

// quoted strips line's quote marker and one optional space.
func quoted(line string) (string, bool) {
	column, text := indent(0, line)
	rest, ok := strings.CutPrefix(text, ">")
	return strings.TrimPrefix(rest, " "), ok && column <= 3
}

// indent returns the text after s's leading spaces and tabs, and the column it
// starts in when s starts in column.
func indent(column int, s string) (int, string) {
	for i := range len(s) {
		switch s[i] {
		case ' ':
			column++
		case '\t':
			column += 4 - column%4
		default:
			return column, s[i:]
		}
	}
	return column, ""
}

// listMarker returns the length of the list marker text starts with, or 0.
func listMarker(text string) int {
	n := 1
	if text == "" || strings.IndexByte("-*+", text[0]) < 0 {
		digits := len(text) - len(strings.TrimLeft(text, "0123456789"))
		if digits == 0 || digits > 9 || digits == len(text) || (text[digits] != '.' && text[digits] != ')') {
			return 0
		}
		n = digits + 1
	}
	if n < len(text) && text[n] != ' ' && text[n] != '\t' {
		return 0
	}
	return n
}

func thematicBreak(text string) bool {
	return text != "" && strings.IndexByte("-*_", text[0]) >= 0 &&
		strings.Count(text, text[:1]) >= 3 && strings.Trim(text, text[:1]+" \t") == ""
}

// startsParagraph reports whether what follows a quote or list marker is a
// paragraph, which the following lines can continue.
func startsParagraph(column int, text string) bool {
	heading := strings.HasPrefix(text, "#") && startsBlock(text)
	return column <= 3 && text != "" && !heading && !thematicBreak(text)
}

// startsBlock reports whether text starts a block that a setext underline
// cannot turn into a heading: another heading, a quote, a list item, or a
// thematic break.
func startsBlock(text string) bool {
	switch text[0] {
	case '#':
		rest := strings.TrimLeft(text, "#")
		return len(text)-len(rest) <= 6 && (rest == "" || rest[0] == ' ' || rest[0] == '\t')
	case '>':
		return true
	case '-', '*', '+', '_':
		if len(text) == 1 || text[1] == ' ' || text[1] == '\t' {
			return true
		}
		return strings.Trim(text, text[:1]+" ") == ""
	}
	rest := strings.TrimLeft(text, "0123456789")
	return len(rest) < len(text) && len(rest) > 1 && (rest[0] == '.' || rest[0] == ')') && (rest[1] == ' ' || rest[1] == '\t')
}

// headingText drops an ATX heading's optional closing run of "#".
func headingText(s string) string {
	s = strings.Trim(s, " \t")
	open := strings.TrimRight(s, "#")
	if open == "" || strings.HasSuffix(open, " ") || strings.HasSuffix(open, "\t") {
		return strings.TrimRight(open, " \t")
	}
	return s
}
