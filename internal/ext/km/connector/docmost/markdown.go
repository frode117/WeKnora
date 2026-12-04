package docmost

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// pmNode is a ProseMirror/TipTap document node. Docmost stores page bodies in
// this format, so the connector needs its own renderer for builds that cannot
// return Markdown directly.
type pmNode struct {
	Type    string         `json:"type"`
	Attrs   map[string]any `json:"attrs"`
	Content []pmNode       `json:"content"`
	Marks   []pmMark       `json:"marks"`
	Text    string         `json:"text"`
}

type pmMark struct {
	Type  string         `json:"type"`
	Attrs map[string]any `json:"attrs"`
}

func renderPageMarkdown(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "", errEmptyPage
	}
	if trimmed[0] != '{' && trimmed[0] != '[' {
		// A JSON string or scalar is not a ProseMirror document. An empty
		// Markdown body arrives here as `""` when a caller forgot to claim it
		// first: that is an empty page, not a malformed response.
		return "", errEmptyPage
	}
	var doc pmNode
	if trimmed[0] == '[' {
		var blocks []pmNode
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return "", errInvalidResponse
		}
		doc = pmNode{Type: "doc", Content: blocks}
	} else if err := json.Unmarshal(trimmed, &doc); err != nil {
		return "", errInvalidResponse
	}
	markdown := normalizeBlankLines(renderBlocks(doc.Content))
	if markdown == "" {
		return "", errEmptyPage
	}
	return markdown, nil
}

func renderBlocks(nodes []pmNode) string {
	parts := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if block := renderBlock(node); block != "" {
			parts = append(parts, block)
		}
	}
	return strings.Join(parts, "\n\n")
}

func renderBlock(node pmNode) string {
	switch node.Type {
	case "doc":
		return renderBlocks(node.Content)
	case "paragraph":
		return renderInline(node.Content)
	case "heading":
		level := intAttr(node.Attrs, "level", 1)
		if level < 1 {
			level = 1
		}
		if level > 6 {
			level = 6
		}
		text := renderInline(node.Content)
		if text == "" {
			return ""
		}
		return strings.Repeat("#", level) + " " + text
	case "bulletList":
		return renderList(node, false)
	case "orderedList":
		return renderList(node, true)
	case "taskList":
		return renderTaskList(node)
	case "blockquote":
		return prefixLines(renderBlocks(node.Content), "> ")
	case "codeBlock":
		return renderCodeBlock(node)
	case "horizontalRule":
		return "---"
	case "hardBreak":
		return ""
	case "table":
		return renderTable(node)
	case "image":
		return imageMarkdown(node)
	case "attachment", "fileAttachment", "file":
		return attachmentMarkdown(node)
	case "video", "audio", "pdf", "embed", "bookmark":
		return mediaMarkdown(node.Type, node)
	case "callout":
		body := renderBlocks(node.Content)
		if title := attrString(node.Attrs, "title", "type"); title != "" && body != "" {
			body = "**" + title + "**\n\n" + body
		}
		return prefixLines(body, "> ")
	case "details":
		body := renderBlocks(node.Content)
		if summary := attrString(node.Attrs, "summary"); summary != "" && body != "" {
			return "**" + summary + "**\n\n" + body
		}
		return body
	case "columns", "column":
		return renderBlocks(node.Content)
	case "mathBlock":
		text := strings.TrimSpace(inlineText(node))
		if text == "" {
			return ""
		}
		return "$$\n" + text + "\n$$"
	case "tableRow", "tableCell", "tableHeader":
		// Rendered as a whole by renderTable; a stray cell is rendered inline.
		return tableCellText(node)
	default:
		if len(node.Content) > 0 {
			return renderBlocks(node.Content)
		}
		return renderInline([]pmNode{node})
	}
}

func renderInline(nodes []pmNode) string {
	var b strings.Builder
	for _, node := range nodes {
		switch node.Type {
		case "text":
			b.WriteString(applyMarks(node.Text, node.Marks))
		case "hardBreak":
			b.WriteString("  \n")
		case "mention":
			name := attrString(node.Attrs, "label", "id")
			if name == "" {
				name = "unknown"
			}
			b.WriteString("@" + name)
		case "emoji":
			b.WriteString(attrString(node.Attrs, "name", "emoji", "text"))
		case "mathInline":
			text := strings.TrimSpace(inlineText(node))
			if text != "" {
				b.WriteString("$" + text + "$")
			}
		case "image":
			b.WriteString(imageMarkdown(node))
		case "attachment", "fileAttachment", "file":
			b.WriteString(attachmentMarkdown(node))
		default:
			if len(node.Content) > 0 {
				b.WriteString(renderInline(node.Content))
			} else if node.Text != "" {
				b.WriteString(node.Text)
			}
		}
	}
	return b.String()
}

// applyMarks wraps text from the innermost mark outwards so the resulting
// Markdown is always well formed, regardless of the order Docmost stored them.
func applyMarks(text string, marks []pmMark) string {
	if text == "" {
		return ""
	}
	find := func(kind string) (map[string]any, bool) {
		for _, mark := range marks {
			if mark.Type == kind {
				return mark.Attrs, true
			}
		}
		return nil, false
	}
	if _, ok := find("code"); ok {
		text = "`" + text + "`"
	}
	if _, ok := find("bold"); ok {
		text = "**" + text + "**"
	}
	if _, ok := find("italic"); ok {
		text = "*" + text + "*"
	}
	if _, ok := find("strike"); ok {
		text = "~~" + text + "~~"
	}
	if _, ok := find("highlight"); ok {
		text = "==" + text + "=="
	}
	if _, ok := find("underline"); ok {
		text = "<u>" + text + "</u>"
	}
	if attrs, ok := find("link"); ok {
		if href := attrString(attrs, "href"); href != "" {
			text = "[" + text + "](" + escapeURL(href) + ")"
		}
	}
	return text
}

func renderList(node pmNode, ordered bool) string {
	start := intAttr(node.Attrs, "start", 1)
	if start < 1 {
		start = 1
	}
	lines := make([]string, 0, len(node.Content))
	index := 0
	for _, item := range node.Content {
		if item.Type != "listItem" {
			continue
		}
		marker := "- "
		if ordered {
			marker = fmt.Sprintf("%d. ", start+index)
		}
		index++
		lines = append(lines, indentItem(marker, renderBlocks(item.Content)))
	}
	return strings.Join(lines, "\n")
}

func renderTaskList(node pmNode) string {
	lines := make([]string, 0, len(node.Content))
	for _, item := range node.Content {
		box := "[ ]"
		if checked, ok := item.Attrs["checked"].(bool); ok && checked {
			box = "[x]"
		}
		lines = append(lines, indentItem("- "+box+" ", renderBlocks(item.Content)))
	}
	return strings.Join(lines, "\n")
}

// indentItem prefixes the first line with the list marker and aligns every
// following line under the item's text, which is what nested lists require.
func indentItem(marker, body string) string {
	body = strings.TrimRight(body, "\n")
	if body == "" {
		return strings.TrimRight(marker, " ")
	}
	lines := strings.Split(body, "\n")
	pad := strings.Repeat(" ", len(marker))
	var b strings.Builder
	b.WriteString(marker)
	b.WriteString(lines[0])
	for _, line := range lines[1:] {
		b.WriteString("\n")
		if line != "" {
			b.WriteString(pad)
			b.WriteString(line)
		}
	}
	return b.String()
}

func renderCodeBlock(node pmNode) string {
	language := strings.TrimSpace(attrString(node.Attrs, "language"))
	if i := strings.IndexAny(language, "\r\n"); i >= 0 {
		language = language[:i]
	}
	text := strings.TrimRight(inlineText(node), "\n")
	fence := "```"
	for strings.Contains(text, fence) {
		fence += "`"
	}
	if text == "" {
		return fence + language + "\n" + fence
	}
	return fence + language + "\n" + text + "\n" + fence
}

func renderTable(node pmNode) string {
	rows := make([][]string, 0, len(node.Content))
	for _, row := range node.Content {
		if row.Type != "tableRow" {
			continue
		}
		cells := make([]string, 0, len(row.Content))
		for _, cell := range row.Content {
			if cell.Type != "tableCell" && cell.Type != "tableHeader" {
				continue
			}
			cells = append(cells, tableCellText(cell))
		}
		if len(cells) > 0 {
			rows = append(rows, cells)
		}
	}
	if len(rows) == 0 {
		return ""
	}
	width := 0
	for _, row := range rows {
		if len(row) > width {
			width = len(row)
		}
	}
	for i, row := range rows {
		if len(row) < width {
			rows[i] = append(row, make([]string, width-len(row))...)
		}
	}
	lines := make([]string, 0, len(rows)+1)
	lines = append(lines, "| "+strings.Join(rows[0], " | ")+" |")
	lines = append(lines, "|"+strings.Repeat(" --- |", width))
	for _, row := range rows[1:] {
		lines = append(lines, "| "+strings.Join(row, " | ")+" |")
	}
	return strings.Join(lines, "\n")
}

// tableCellText flattens a cell onto one line: a newline would end the row.
func tableCellText(cell pmNode) string {
	text := strings.Join(strings.Fields(renderBlocks(cell.Content)), " ")
	return strings.ReplaceAll(text, "|", "\\|")
}

func imageMarkdown(node pmNode) string {
	src := attrString(node.Attrs, "src", "url")
	if src == "" {
		if id := attrString(node.Attrs, "attachmentId", "attachment_id"); id != "" {
			src = "attachment:" + id
		}
	}
	if src == "" {
		return ""
	}
	alt := attrString(node.Attrs, "alt", "title", "name")
	return "![" + alt + "](" + escapeURL(src) + ")"
}

func attachmentMarkdown(node pmNode) string {
	name := attrString(node.Attrs, "fileName", "filename", "name", "title")
	target := attrString(node.Attrs, "src", "url", "href")
	if target == "" {
		if id := attrString(node.Attrs, "attachmentId", "attachment_id", "id"); id != "" {
			target = "attachment:" + id
		}
	}
	if target == "" {
		if name != "" {
			return "[attachment: " + name + "]"
		}
		return ""
	}
	if name == "" {
		name = target
	}
	return "[" + name + "](" + escapeURL(target) + ")"
}

func mediaMarkdown(kind string, node pmNode) string {
	src := attrString(node.Attrs, "src", "url", "href")
	label := attrString(node.Attrs, "title", "name", "provider", "alt")
	if src == "" {
		if label != "" {
			return "[" + kind + ": " + label + "]"
		}
		return ""
	}
	if label == "" {
		label = kind
	}
	return "[" + label + "](" + escapeURL(src) + ")"
}

func inlineText(node pmNode) string {
	var b strings.Builder
	for _, child := range node.Content {
		switch child.Type {
		case "text":
			b.WriteString(child.Text)
		case "hardBreak":
			b.WriteString("\n")
		default:
			if len(child.Content) > 0 {
				b.WriteString(inlineText(child))
			}
		}
	}
	return b.String()
}

func prefixLines(text, prefix string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if line == "" {
			lines[i] = strings.TrimRight(prefix, " ")
			continue
		}
		lines[i] = prefix + line
	}
	return strings.Join(lines, "\n")
}

func normalizeBlankLines(text string) string {
	for strings.Contains(text, "\n\n\n") {
		text = strings.ReplaceAll(text, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(text)
}

// escapeURL keeps a URL inside Markdown parentheses without changing its target.
func escapeURL(value string) string {
	return strings.NewReplacer(
		" ", "%20", "(", "%28", ")", "%29", "\n", "", "\r", "",
	).Replace(strings.TrimSpace(value))
}

func attrString(attrs map[string]any, keys ...string) string {
	for _, key := range keys {
		value, ok := attrs[key]
		if !ok || value == nil {
			continue
		}
		switch v := value.(type) {
		case string:
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		case bool:
			continue
		case float64:
			return fmt.Sprintf("%g", v)
		case json.Number:
			return v.String()
		}
	}
	return ""
}

func intAttr(attrs map[string]any, key string, fallback int) int {
	value, ok := attrs[key]
	if !ok {
		return fallback
	}
	switch v := value.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		if parsed, err := v.Int64(); err == nil {
			return int(parsed)
		}
	}
	return fallback
}
