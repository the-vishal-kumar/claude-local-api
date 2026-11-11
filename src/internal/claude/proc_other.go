//go:build !unix

package claude

import "os/exec"

// configureProcessGroup is a no-op off Unix: exec.CommandContext kills the
// CLI itself, but not processes it started.
func configureProcessGroup(*exec.Cmd) {}

func killGroup(*exec.Cmd) {}
