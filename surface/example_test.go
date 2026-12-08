package surface_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/dariuszporowski/go-surface/surface"
)

// Compare two versions of a module on disk: changing a function signature
// breaks callers, while adding a function is compatible.
func Example() {
	old := writeModule("func Hello(name string) string { return name }\n")
	defer os.RemoveAll(old)
	new := writeModule("func Hello(name string, loud bool) string { return name }\n\nfunc Bye() {}\n")
	defer os.RemoveAll(new)

	result, err := surface.Compare(context.Background(), surface.Request{
		Old:    surface.DirectorySource(old),
		New:    surface.DirectorySource(new),
		Policy: surface.Policy{Offline: true},
	})
	if result == nil {
		log.Fatal(err)
	}
	fmt.Println("API change:", result.APIChange)
	fmt.Println("minimum bump:", result.Modules[0].MinimumAPIBump)
	// Canonical change order depends on the build context.
	for _, change := range result.Changes {
		fmt.Printf("%s %s: %s\n", change.Compatibility, *change.Symbol, change.Reason)
	}
	fmt.Println("exit code:", result.ExitCode())
	// Unordered output:
	// API change: breaking
	// minimum bump: major
	// breaking Hello: changed from func(string) string to func(string, bool) string
	// compatible Bye: added
	// exit code: 1
}

// writeModule writes module example.com/greet with one package declaring api
// and returns its directory.
func writeModule(api string) string {
	root, err := os.MkdirTemp("", "surface-example-")
	if err != nil {
		log.Fatal(err)
	}
	for name, content := range map[string]string{
		"go.mod":         "module example.com/greet\n\ngo 1.26.0\n",
		"greet/greet.go": "package greet\n\n" + api,
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			log.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			log.Fatal(err)
		}
	}
	return root
}
