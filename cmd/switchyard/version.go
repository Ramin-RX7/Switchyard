package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// Set by the release build using linker flags.
var version = "dev"
var commit string

func versionLine() string {
	revision := commit
	if revision == "" {
		revision = "unknown"
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, setting := range info.Settings {
				if setting.Key == "vcs.revision" {
					revision = setting.Value
					break
				}
			}
		}
	}
	return fmt.Sprintf("Switchyard %s (commit %s, %s)", version, revision, runtime.Version())
}
