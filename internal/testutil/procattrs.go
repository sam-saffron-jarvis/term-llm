package testutil

import (
	"github.com/term-llm/term-llm/internal/testutil/processinfo"
)

// KillProcess forcefully terminates pid.
func KillProcess(pid int) error { return processinfo.KillProcess(pid) }
