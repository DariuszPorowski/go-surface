//go:build ignore

// Notices writes the license and notice files of the Go standard library and
// of every module linked into the gsfc executable for the given release
// targets into one text file, which binary distributions must include.
//
// Usage (from the repository root):
//
//	go run scripts/notices.go OUTPUT GOOS/GOARCH...
package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/module"
)

const (
	entrypoint = "./cmd/gsfc"
	// Linked module identity: path, resolved version and source directory.
	listFormat = `{{if not .Standard}}{{with .Module}}{{if not .Main}}` +
		`{{.Path}}{{"\t"}}{{with .Replace}}{{.Path}}@{{.Version}}{{"\t"}}{{.Dir}}{{else}}{{.Version}}{{"\t"}}{{.Dir}}{{end}}{{"\n"}}` +
		`{{end}}{{end}}{{end}}`
	rule = "================================================================================"
)

type linked struct{ version, dir string }

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: go run scripts/notices.go OUTPUT GOOS/GOARCH...")
	}
	output := args[0]
	modules := map[string]linked{}
	for _, target := range args[1:] {
		goos, goarch, ok := strings.Cut(target, "/")
		if !ok || goos == "" || goarch == "" || strings.Contains(goarch, "/") {
			return fmt.Errorf("target %q is not GOOS/GOARCH", target)
		}
		listed, err := goCommand([]string{"GOOS=" + goos, "GOARCH=" + goarch, "CGO_ENABLED=0"},
			"list", "-mod=readonly", "-deps", "-f", listFormat, entrypoint)
		if err != nil {
			return fmt.Errorf("list %s dependencies: %w", target, err)
		}
		for line := range strings.Lines(listed) {
			fields := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
			if len(fields) != 3 || fields[2] == "" {
				return fmt.Errorf("module %q has no local source directory", line)
			}
			if err := module.CheckPath(fields[0]); err != nil {
				return err
			}
			modules[fields[0]] = linked{version: fields[1], dir: fields[2]}
		}
	}
	goroot, err := goCommand(nil, "env", "GOROOT")
	if err != nil {
		return err
	}
	goversion, err := goCommand(nil, "env", "GOVERSION")
	if err != nil {
		return err
	}
	var notices bytes.Buffer
	notices.WriteString("gsfc includes the Go standard library and the modules below. Their license\nand notice files follow.\n")
	if err := appendNotices(&notices, "go "+strings.TrimSpace(goversion), strings.TrimSpace(goroot)); err != nil {
		return fmt.Errorf("Go toolchain: %w", err)
	}
	for _, path := range slices.Sorted(maps.Keys(modules)) {
		if err := appendNotices(&notices, path+" "+modules[path].version, modules[path].dir); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return err
	}
	return os.WriteFile(output, notices.Bytes(), 0o644)
}

func goCommand(env []string, args ...string) (string, error) {
	command := exec.Command("go", args...)
	command.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	data, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("go %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(data), nil
}

// appendNotices appends the top-level license, notice and patent files of dir
// under a heading with the module and file name.
func appendNotices(notices *bytes.Buffer, title, dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	copied := 0
	for _, entry := range entries {
		name := strings.ToUpper(entry.Name())
		if !entry.Type().IsRegular() || !slices.ContainsFunc([]string{"LICENSE", "LICENCE", "COPYING", "NOTICE", "PATENTS"}, func(prefix string) bool {
			return strings.HasPrefix(name, prefix)
		}) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return err
		}
		fmt.Fprintf(notices, "\n%s\n%s: %s\n%s\n\n", rule, title, entry.Name(), rule)
		notices.Write(bytes.TrimRight(data, "\r\n"))
		notices.WriteByte('\n')
		copied++
	}
	if copied == 0 {
		return fmt.Errorf("no license file in %s", dir)
	}
	return nil
}
