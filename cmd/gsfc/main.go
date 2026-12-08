package main

import (
	"context"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/dariuszporowski/go-surface/internal/cmd"
	"github.com/dariuszporowski/go-surface/surface"
)

// Release builds inject these with -X main.version=... -X main.commit=... -X main.date=...
var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	os.Exit(run())
}

// run returns the process exit code so deferred cleanup completes before os.Exit.
// The authorized same-binary analysis worker is routed before any CLI or signal
// setup so its cancellation remains owned by the parent process.
func run() int {
	if code, ok := surface.RunWorker(); ok {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return cmd.Execute(ctx, os.Args[1:], os.Stdout, os.Stderr, buildMetadata())
}

// buildMetadata prefers linked release values and otherwise reports honest Go
// build information, marking modified source trees as dirty.
func buildMetadata() cmd.Metadata {
	m := cmd.Metadata{Version: version, Revision: commit, Date: date}
	dirty := false
	if info, ok := debug.ReadBuildInfo(); ok {
		if m.Version == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
			m.Version = info.Main.Version
		}
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				if m.Revision == "unknown" {
					m.Revision = setting.Value
				}
			case "vcs.time":
				if m.Date == "unknown" {
					m.Date = setting.Value
				}
			case "vcs.modified":
				dirty = setting.Value == "true"
			}
		}
	}
	if dirty && m.Revision != "unknown" && !strings.HasSuffix(m.Revision, "+dirty") {
		m.Revision += "+dirty"
	}
	return m
}
