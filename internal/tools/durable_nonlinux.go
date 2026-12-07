//go:build !linux

package tools

import "context"

// The Linux PID namespace check does not apply on these platforms.
func workerPIDNamespace(context.Context, string) (string, error)     { return "", nil }
func (*jobManager) checkJobNamespace(context.Context, jobMeta) error { return nil }
