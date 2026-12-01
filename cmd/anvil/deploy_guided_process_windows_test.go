//go:build windows

package main

import "syscall"

func guidedProcessGroup() *syscall.SysProcAttr {
	return nil
}
