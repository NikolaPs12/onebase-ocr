//go:build !windows

package llm

import "os/exec"

func configureDetachedLlamaCmd(_ *exec.Cmd) {}

func killExternalLlamaOnPort(_ int) error { return nil }
