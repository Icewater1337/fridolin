//go:build windows

package nodeagent

import (
	"errors"
	"os/exec"
	"os/user"
)

func runAs(*exec.Cmd, *user.User) error {
	return errors.New("native FrIDE instances run on Linux only")
}

func chownTree(string, *user.User) error {
	return errors.New("native FrIDE instances run on Linux only")
}
