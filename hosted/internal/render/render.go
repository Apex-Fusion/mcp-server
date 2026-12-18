// Package render preserves the text and machine-readable fences used by MCP clients.
package render

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

func Units(lovelace int64) string {
	if lovelace < 0 {
		return fmt.Sprintf("-%d.%06d", -(lovelace / 1_000_000), -(lovelace % 1_000_000))
	}
	return fmt.Sprintf("%d.%06d", lovelace/1_000_000, lovelace%1_000_000)
}

var controls = regexp.MustCompile(`[\x00-\x1f\x7f-\x9f\x{2028}\x{2029}]+`)
var invisible = regexp.MustCompile(`[\x{ad}\x{61c}\x{180e}\x{200b}-\x{200f}\x{202a}-\x{202e}\x{2060}-\x{2064}\x{2066}-\x{2069}\x{fe00}-\x{fe0f}\x{feff}\x{e0000}-\x{e007f}\x{e0100}-\x{e01ef}]`)
var escape = strings.NewReplacer("|", "¦", "`", "'")

func Cell(text string, limit int) string {
	s := strings.TrimSpace(escape.Replace(invisible.ReplaceAllString(controls.ReplaceAllString(text, " "), "")))
	if utf8.RuneCountInString(s) > limit {
		return string([]rune(s)[:limit-1]) + "…"
	}
	return s
}
func Failure(action string, err error, tips ...string) string {
	var text strings.Builder
	fmt.Fprintf(&text, "Failed to %s: %s\n\n**Troubleshooting Tips:**", action, Cell(err.Error(), 800))
	for i, tip := range tips {
		fmt.Fprintf(&text, "\n%d. %s", i+1, tip)
	}
	return text.String()
}
func WithJSON(markdown string, details any) (string, error) {
	var b bytes.Buffer
	b.WriteString(markdown)
	b.WriteString("\n\n```json\n")
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(details); err != nil {
		return "", err
	}
	b.WriteString("```")
	return b.String(), nil
}
