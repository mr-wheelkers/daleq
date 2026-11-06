//go:build !windows

package main

// Plugins compiled into daleq. (The iOS plugin needs macOS to have simulators; elsewhere it offers no pool.)
import _ "github.com/mr-wheelkers/claude-the-dispatcher/internal/plugins/ios"
