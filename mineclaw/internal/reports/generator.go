package reports

import (
	"fmt"
	"html"
	"regexp"
	"strings"
)

var (
	reInlineCode = regexp.MustCompile("`([^`]+)`")
	reBold       = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	reItalic     = regexp.MustCompile(`\*([^*]+)\*`)
	reLink       = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)\s]+)\)`)
)

// RenderMarkdownToSafeHTML converts Markdown into sanitized, email-compatible HTML with inline CSS.
// All raw HTML/script tags in input are escaped before formatting so XSS payloads cannot execute.
func RenderMarkdownToSafeHTML(title, md string) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var body strings.Builder
	inCode := false
	inList := false
	inTable := false

	closeList := func() {
		if inList {
			body.WriteString("</ul>\n")
			inList = false
		}
	}
	closeTable := func() {
		if inTable {
			body.WriteString("</tbody></table>\n")
			inTable = false
		}
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		if strings.HasPrefix(trimmed, "```") {
			closeList()
			closeTable()
			if !inCode {
				inCode = true
				body.WriteString(`<pre style="background:#161b22;color:#e6edf3;padding:12px;border-radius:6px;overflow-x:auto;font-family:monospace;font-size:13px;"><code>`)
			} else {
				inCode = false
				body.WriteString("</code></pre>\n")
			}
			continue
		}
		if inCode {
			body.WriteString(html.EscapeString(line) + "\n")
			continue
		}

		if trimmed == "" {
			closeList()
			closeTable()
			continue
		}

		// Markdown table detection
		if strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|") {
			closeList()
			cells := splitTableRow(trimmed)
			if !inTable {
				// Check if next line is separator |---|---|
				isHeader := i+1 < len(lines) && isTableSep(strings.TrimSpace(lines[i+1]))
				inTable = true
				body.WriteString(`<table style="border-collapse:collapse;width:100%;margin:12px 0;font-size:14px;">`)
				if isHeader {
					body.WriteString("<thead><tr>")
					for _, c := range cells {
						body.WriteString(`<th style="border:1px solid #d0d7de;padding:8px;background:#f6f8fa;text-align:left;">` + formatInline(c) + "</th>")
					}
					body.WriteString("</tr></thead><tbody>\n")
					i++ // skip separator
					continue
				}
				body.WriteString("<tbody>\n")
			}
			body.WriteString("<tr>")
			for _, c := range cells {
				body.WriteString(`<td style="border:1px solid #d0d7de;padding:8px;">` + formatInline(c) + "</td>")
			}
			body.WriteString("</tr>\n")
			continue
		}
		closeTable()

		// Headings
		if strings.HasPrefix(trimmed, "### ") {
			closeList()
			body.WriteString(`<h3 style="margin:16px 0 8px;color:#1f2328;">` + formatInline(trimmed[4:]) + "</h3>\n")
			continue
		}
		if strings.HasPrefix(trimmed, "## ") {
			closeList()
			body.WriteString(`<h2 style="margin:20px 0 10px;color:#1f2328;border-bottom:1px solid #d0d7de;padding-bottom:4px;">` + formatInline(trimmed[3:]) + "</h2>\n")
			continue
		}
		if strings.HasPrefix(trimmed, "# ") {
			closeList()
			body.WriteString(`<h1 style="margin:0 0 14px;color:#1f2328;">` + formatInline(trimmed[2:]) + "</h1>\n")
			continue
		}

		// Bullet list
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			if !inList {
				inList = true
				body.WriteString(`<ul style="margin:8px 0 12px 20px;padding:0;">` + "\n")
			}
			body.WriteString(`<li style="margin:4px 0;">` + formatInline(trimmed[2:]) + "</li>\n")
			continue
		}
		closeList()

		// Horizontal rule
		if trimmed == "---" || trimmed == "***" {
			body.WriteString(`<hr style="border:none;border-top:1px solid #d0d7de;margin:16px 0;"/>` + "\n")
			continue
		}

		body.WriteString(`<p style="margin:8px 0;line-height:1.6;color:#24292f;">` + formatInline(trimmed) + "</p>\n")
	}

	if inCode {
		body.WriteString("</code></pre>\n")
	}
	closeList()
	closeTable()

	safeTitle := html.EscapeString(title)
	return fmt.Sprintf(`<!DOCTYPE html><html><head><meta charset="utf-8"><title>%s</title></head><body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif;max-width:760px;margin:0 auto;padding:24px;background:#ffffff;color:#24292f;">%s</body></html>`, safeTitle, body.String())
}

func formatInline(s string) string {
	escaped := html.EscapeString(s)
	escaped = reInlineCode.ReplaceAllString(escaped, `<code style="background:#f6f8fa;padding:2px 5px;border-radius:4px;font-family:monospace;">$1</code>`)
	escaped = reBold.ReplaceAllString(escaped, `<strong>$1</strong>`)
	escaped = reItalic.ReplaceAllString(escaped, `<em>$1</em>`)
	escaped = reLink.ReplaceAllString(escaped, `<a href="$2" style="color:#0969da;text-decoration:none;" target="_blank" rel="noopener noreferrer">$1</a>`)
	return escaped
}

func splitTableRow(row string) []string {
	inner := strings.Trim(row, "|")
	parts := strings.Split(inner, "|")
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = strings.TrimSpace(p)
	}
	return out
}

func isTableSep(row string) bool {
	if !strings.HasPrefix(row, "|") {
		return false
	}
	for _, r := range row {
		if r != '|' && r != '-' && r != ':' && r != ' ' {
			return false
		}
	}
	return strings.Contains(row, "-")
}
