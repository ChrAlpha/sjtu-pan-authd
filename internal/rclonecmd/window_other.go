//go:build !windows

package rclonecmd

import "os/exec"

func hideWindow(*exec.Cmd) {}
