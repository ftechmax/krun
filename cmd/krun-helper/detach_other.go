//go:build !linux

package main

// detachOutput has nothing to do here: on Windows the elevated writer has its
// own hidden console and inherits no output from the CLI.
func detachOutput() error { return nil }
