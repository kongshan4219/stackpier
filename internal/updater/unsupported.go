//go:build !linux

package updater

import "os/exec"

func Dispatch([]string) (bool, error) { return false, nil }

func runInstaller(cmd *exec.Cmd) error { return cmd.Run() }
