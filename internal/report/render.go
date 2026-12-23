package report

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/dariuszporowski/go-surface/internal/diff"
)

type Options struct {
	Format          string
	PrintCompatible bool
}

// Literal returns value for terminal and CI log display. A value made only of
// printable characters is returned unchanged. Anything else, such as escape
// sequences, line breaks, invisible format characters, invalid UTF-8 or a
// GitHub Actions workflow command marker (a leading "::" or "##[" anywhere),
// is Go-quoted with '#' escaped, so source-derived text can neither act on a
// terminal or CI runner nor forge report lines.
func Literal(value string) string {
	if displayable(value) {
		return value
	}
	return strings.ReplaceAll(strconv.Quote(value), "#", `\x23`)
}

func displayable(value string) bool {
	if value == "" || !utf8.ValidString(value) || strings.HasPrefix(value, "::") || strings.Contains(value, "##[") {
		return false
	}
	for _, r := range value {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// markdownEscaper neutralizes Markdown syntax, autolinks, mentions and math in
// HTML-escaped text.
var markdownEscaper = strings.NewReplacer("|", "&#124;", "`", "&#96;", "*", "&#42;", "_", "&#95;", "[", "&#91;", "]", "&#93;",
	"\\", "&#92;", ":", "&#58;", "~", "&#126;", "$", "&#36;", "@", "&#64;")

// wwwAutolink matches the start of a link that GitHub creates without a
// scheme, such as one in the import path www.example.com/pkg.
var wwwAutolink = regexp.MustCompile(`(?i)(www)\.`)

func markdown(value string) string {
	return wwwAutolink.ReplaceAllString(markdownEscaper.Replace(html.EscapeString(Literal(value))), "$1&#46;")
}

func Render(writer io.Writer, result diff.Result, options Options) error {
	if err := result.Validate(); err != nil {
		return fmt.Errorf("invalid report: %w", err)
	}
	result.Changes = slices.Clone(result.Changes)
	for i := range result.Changes {
		result.Changes[i].Contexts = slices.Clone(result.Changes[i].Contexts)
	}
	result.Contexts = slices.Clone(result.Contexts)
	result.Modules = slices.Clone(result.Modules)
	result.Diagnostics = slices.Clone(result.Diagnostics)
	result.Canonicalize()
	var output bytes.Buffer
	switch options.Format {
	case "json":
		var encoded bytes.Buffer
		encoder := json.NewEncoder(&encoded)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(result); err != nil {
			return err
		}
		// The encoder escapes ASCII controls, but leaves C1 controls and
		// invisible format characters literal. Escape them without changing
		// JSON values; raw newlines here belong only to the indentation.
		for _, r := range encoded.String() {
			if r == '#' || (r != '\n' && !unicode.IsPrint(r)) {
				for _, unit := range utf16.Encode([]rune{r}) {
					fmt.Fprintf(&output, "\\u%04x", unit)
				}
			} else {
				output.WriteRune(r)
			}
		}
	case "text", "markdown":
		renderHuman(&output, result, options.PrintCompatible, options.Format == "markdown")
	default:
		return errors.New("format must be text, json or markdown")
	}
	_, err := io.Copy(writer, &output)
	return err
}

// severity lists the changes that need attention first.
var severity = map[diff.Compatibility]int{diff.Incompatible: 0, diff.Unqualified: 1, diff.Compatible: 2, diff.Informational: 3}

var originNote = map[diff.Origin]string{diff.Exposed: " (exposed dependency)", diff.DependencyOnly: " (dependency only)"}

func counts(c diff.Counts) string {
	return fmt.Sprintf("%d breaking, %d compatible, %d informational, %d unknown", c.Breaking, c.Compatible, c.Informational, c.Unknown)
}

// source describes one side of the comparison by its requested revision and
// the commit compared, or by the fingerprint of a directory's contents.
func source(input diff.Input) string {
	short := func(id string) string { return id[:min(12, len(id))] }
	name, id := "local directory", short(input.ID)
	if anchor := input.AnchorID; anchor != nil {
		name = input.Requested.Ref
		if name == "" || strings.EqualFold(name, *anchor) {
			name = short(*anchor)
		}
		if *anchor != input.ID {
			id = "merge base " + id
		}
	}
	if name == id {
		return name
	}
	return name + " (" + id + ")"
}

// renderHuman presents a canonical result as text or Markdown: a summary,
// then each module's version advice and module-level changes, then the
// changes of each package, most severe first, then diagnostics. Every
// source-derived value is escaped for the format.
func renderHuman(w io.Writer, result diff.Result, printCompatible, md bool) {
	literal := Literal
	if md {
		literal = markdown
	}
	var out strings.Builder
	block := func(header string, items []string) {
		if header != "" && md {
			fmt.Fprintf(&out, "### %s\n\n", header)
		} else if header != "" {
			fmt.Fprintln(&out, header)
		}
		for _, item := range items {
			switch {
			case md:
				fmt.Fprintf(&out, "- %s\n", item)
			case header != "":
				fmt.Fprintf(&out, "  %s\n", item)
			default:
				fmt.Fprintln(&out, item)
			}
		}
		fmt.Fprintln(&out)
	}
	if md {
		fmt.Fprint(&out, "## Go API compatibility\n\n")
	}
	contexts := make([]string, len(result.Contexts))
	for i, context := range result.Contexts {
		contexts[i] = literal(context.ID)
	}
	summary := []string{
		fmt.Sprintf("Status: %s; public API: %s; scope: %s", result.Status, result.APIChange, result.Scope.Kind),
		"Compared: " + literal(source(result.Inputs.Old)) + " with " + literal(source(result.Inputs.New)),
		"Build contexts: " + strings.Join(contexts, ", "),
		"Public changes: " + counts(result.Summary),
	}
	if result.Policy.CompareImports || result.DependencySummary != (diff.Counts{}) {
		summary = append(summary, "Dependency-only changes: "+counts(result.DependencySummary))
	}
	block("", summary)

	entry := func(c diff.Change) string {
		class := string(c.Compatibility)
		if md && (c.Compatibility == diff.Incompatible || c.Compatibility == diff.Unqualified) {
			class = "**" + class + "**"
		}
		text := literal(c.Reason)
		if c.Symbol != nil {
			subject := *c.Symbol
			if c.Details.Member != nil {
				subject += "." + *c.Details.Member
			}
			text = literal(subject) + ": " + text
		}
		var tags strings.Builder
		tags.WriteString(literal(c.RuleID))
		if len(c.Contexts) < len(result.Contexts) {
			for _, context := range c.Contexts {
				tags.WriteString("; " + literal(context))
			}
		}
		return fmt.Sprintf("%s: %s [%s]", class, text, tags.String())
	}
	changes := slices.DeleteFunc(slices.Clone(result.Changes), func(c diff.Change) bool {
		return c.Compatibility == diff.Compatible && !printCompatible
	})
	group := func(c diff.Change) string {
		if c.Package == nil {
			return ""
		}
		return *c.Package + "\x00" + string(c.Origin)
	}
	slices.SortStableFunc(changes, func(a, b diff.Change) int {
		subject := func(c diff.Change) string {
			if c.Symbol == nil {
				return ""
			}
			if c.Details.Member == nil {
				return *c.Symbol
			}
			return *c.Symbol + "." + *c.Details.Member
		}
		return cmp.Or(strings.Compare(group(a), group(b)), cmp.Compare(severity[a.Compatibility], severity[b.Compatibility]),
			strings.Compare(subject(a), subject(b)), strings.Compare(a.RuleID, b.RuleID), strings.Compare(a.ID, b.ID))
	})

	for _, module := range result.Modules {
		header := "Module " + literal(module.Key)
		if path := cmp.Or(module.NewPath, module.OldPath); path != nil {
			header += " (" + literal(*path) + ")"
		}
		items := []string{fmt.Sprintf("Minimum API bump: %s (%s)", module.MinimumAPIBump, literal(module.VersionAdvice.Scope))}
		if len(module.VersionAdvice.Caveats) > 0 {
			caveats := make([]string, len(module.VersionAdvice.Caveats))
			for i, caveat := range module.VersionAdvice.Caveats {
				caveats[i] = literal(caveat)
			}
			items = append(items, "Caveats: "+strings.Join(caveats, ", "))
		}
		for _, c := range changes {
			if c.Package == nil && c.Module == module.Key {
				items = append(items, entry(c))
			}
		}
		block(header, items)
	}
	for start := 0; start < len(changes); {
		end := start + 1
		for end < len(changes) && group(changes[end]) == group(changes[start]) {
			end++
		}
		if changes[start].Package != nil {
			items := make([]string, 0, end-start)
			for _, c := range changes[start:end] {
				items = append(items, entry(c))
			}
			block(literal(*changes[start].Package)+originNote[changes[start].Origin], items)
		}
		start = end
	}
	if len(result.Diagnostics) > 0 {
		items := make([]string, len(result.Diagnostics))
		for i, d := range result.Diagnostics {
			items[i] = literal(d.Code) + ": " + literal(d.Message)
			if d.Context != nil {
				items[i] += " [" + literal(*d.Context) + "]"
			}
		}
		block("Diagnostics", items)
	}
	_, _ = io.WriteString(w, strings.TrimRight(out.String(), "\n")+"\n")
}

// OutputPath resolves a report destination and rejects one inside any
// protected root. Containment is checked both by resolved path and by file
// identity of every destination ancestor, so symlinks, junctions or bind
// mounts that alias a protected root cannot bypass it. A protected root that
// does not exist cannot contain the destination and is skipped.
func OutputPath(filename string, protectedRoots []string) (string, error) {
	absolute, err := filepath.Abs(filename)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absolute))
	if err != nil {
		return "", fmt.Errorf("report parent directory: %w", err)
	}
	target := filepath.Join(parent, filepath.Base(absolute))
	if info, err := os.Lstat(target); err == nil {
		if !info.Mode().IsRegular() {
			return "", errors.New("report destination must be a regular file, not a symlink or directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var ancestors []os.FileInfo
	for directory := parent; ; directory = filepath.Dir(directory) {
		info, err := os.Stat(directory)
		if err != nil {
			return "", fmt.Errorf("report parent directory: %w", err)
		}
		ancestors = append(ancestors, info)
		if filepath.Dir(directory) == directory {
			break
		}
	}
	for _, root := range protectedRoots {
		info, err := os.Stat(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			return "", err
		}
		relative, err := filepath.Rel(resolved, target)
		inside := err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
		if inside || slices.ContainsFunc(ancestors, func(ancestor os.FileInfo) bool { return os.SameFile(ancestor, info) }) {
			return "", errors.New("report destination must be outside analyzed source and Git metadata roots")
		}
	}
	return target, nil
}

// WriteFile renders result into filename through Publish.
func WriteFile(filename string, protectedRoots []string, result diff.Result, options Options) error {
	return Publish(filename, protectedRoots, func(w io.Writer) error { return Render(w, result, options) })
}

// Publish atomically replaces filename, which must be outside every protected
// root, with the output of render. The destination is checked again before
// publication, and an older file is preserved if rendering fails.
func Publish(filename string, protectedRoots []string, render func(io.Writer) error) (err error) {
	target, err := OutputPath(filename, protectedRoots)
	if err != nil {
		return err
	}
	output, err := os.CreateTemp(filepath.Dir(target), ".go-surface-report-")
	if err != nil {
		return err
	}
	temp := output.Name()
	defer func() {
		if removeErr := os.Remove(temp); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()
	renderErr := render(output)
	syncErr := output.Sync()
	closeErr := output.Close()
	if err := errors.Join(renderErr, syncErr, closeErr); err != nil {
		return err
	}
	// Recheck at publication: the destination or a protected root may have
	// changed while the report was rendered.
	again, err := OutputPath(filename, protectedRoots)
	if err != nil {
		return err
	}
	if again != target {
		return errors.New("report destination changed before publication")
	}
	return os.Rename(temp, target)
}
