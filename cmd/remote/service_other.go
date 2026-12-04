//go:build !windows && !linux

package main

import "errors"

func runServiceCommand(_ []string) error {
	return errors.New("service subcommand is only supported on Windows (SCM) and Linux (systemd)")
}
