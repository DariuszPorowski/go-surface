package surface

import (
	"io"

	"github.com/dariuszporowski/go-surface/internal/report"
)

// Format selects how [Render] presents a report.
type Format string

// Report formats.
const (
	// FormatText is human-readable text, with nonprinting characters escaped.
	FormatText Format = "text"
	// FormatJSON is the complete versioned machine report.
	FormatJSON Format = "json"
	// FormatMarkdown is text escaped for Markdown, such as a pull request
	// comment or step summary.
	FormatMarkdown Format = "markdown"
)

// RenderOptions controls how [Render] presents a report.
type RenderOptions struct {
	// Format selects the presentation. Default: FormatText.
	Format Format
	// PrintCompatible includes compatible changes in text and Markdown
	// output. JSON output always includes every change.
	PrintCompatible bool
}

// Render validates result and writes it to w in a stable order. Every
// source-derived value is escaped in text and Markdown. Nothing is written
// when result is invalid or the format is unknown.
func Render(w io.Writer, result Result, options RenderOptions) error {
	format := options.Format
	if format == "" {
		format = FormatText
	}
	return report.Render(w, engineResult(result), report.Options{Format: string(format), PrintCompatible: options.PrintCompatible})
}
