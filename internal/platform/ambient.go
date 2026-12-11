package platform

import (
	"os"
	"os/exec"
)

// Getenv is the process's environment variable name: for the few callers
// below internal/ that must read it (native FrIDE instances' PATH).
func Getenv(name string) string { return os.Getenv(name) }

// LookPath finds program on the process's PATH.
func LookPath(program string) (string, error) { return exec.LookPath(program) }
