//go:build !windows

package notify

import "syscall"

// hiddenWindow is a no-op off Windows: there is no console to hide.
func hiddenWindow() *syscall.SysProcAttr { return nil }
