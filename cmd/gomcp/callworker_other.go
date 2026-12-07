//go:build !unix && !windows

package main

import "os/exec"

func detachCall(cmd *exec.Cmd) {}
