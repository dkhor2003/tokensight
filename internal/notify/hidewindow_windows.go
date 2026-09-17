//go:build windows

package notify

import "syscall"

// hiddenWindow stops a console window flashing on screen for every
// notification.
//
// powershell.exe is a console application, so spawning it from a process that
// has no console of its own — tokensight run detached, from a shortcut, or as
// a service — makes Windows allocate one. The user sees a black box blink on
// every alert, which is a poor look for a tool whose job is to be unobtrusive
// until it matters.
//
// The one build-tagged file in this package, because syscall.SysProcAttr has
// different fields on every OS and no amount of interface design makes that
// portable. Everything a reviewer needs to check about a notification — the
// argv, the environment, the persistence — stays in the tagless files.
func hiddenWindow() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true}
}
