//go:build !windows && !linux

package encguard

import "syscall"

func armParentDeath(*syscall.SysProcAttr) {}
