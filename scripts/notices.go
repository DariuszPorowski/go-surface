//go:build ignore

// Notices collects the license and notice files of the Go toolchain and of
// every module linked into the gsfc executable for the given release
// targets, so binary archives can reproduce them.
//
// Usage (from the repository root):
//
//	go run scripts/notices.go OUTPUT GOOS/GOARCH...
//
// OUTPUT receives modules.txt plus one directory per module path, and go/ for
// the toolchain. An existing OUTPUT is replaced only when it is empty or was
// produced by this program.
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
	index      = "modules.txt"
	// Linked module identity: path, resolved version and source directory.
	listFormat = `{{if not .Standard}}{{with .Module}}{{if not .Main}}` +
		`{{.Path}}{{"\t"}}{{with .Replace}}{{.Path}}@{{.Version}}{{"\t"}}{{.Dir}}{{else}}{{.Version}}{{"\t"}}{{.Dir}}{{end}}{{"\n"}}` +
		`{{end}}{{end}}{{end}}`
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
	if err := prepare(output); err != nil {
		return err
	}
	if err := copyNotices(strings.TrimSpace(goroot), filepath.Join(output, "go")); err != nil {
		return fmt.Errorf("Go toolchain: %w", err)
	}
	lines := []string{"go " + strings.TrimSpace(goversion)}
	for _, path := range slices.Sorted(maps.Keys(modules)) {
		if err := copyNotices(modules[path].dir, filepath.Join(output, filepath.FromSlash(path))); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		lines = append(lines, path+" "+modules[path].version)
	}
	return os.WriteFile(filepath.Join(output, index), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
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

// prepare empties output only when it holds a previous generation.
func prepare(output string) error {
	entries, err := os.ReadDir(output)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case len(entries) == 0:
	default:
		if _, err := os.Stat(filepath.Join(output, index)); err != nil {
			return fmt.Errorf("refusing to replace %s: it was not produced by this program", output)
		}
		if err := os.RemoveAll(output); err != nil {
			return err
		}
	}
	return os.MkdirAll(output, 0o755)
}

// copyNotices copies the top-level license, notice and patent files of dir.
func copyNotices(dir, destination string) error {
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
		if err := os.MkdirAll(destination, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(destination, entry.Name()), data, 0o644); err != nil {
			return err
		}
		copied++
	}
	if copied == 0 {
		return fmt.Errorf("no license file in %s", dir)
	}
	return nil
}
