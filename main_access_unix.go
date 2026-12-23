//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package main

import "syscall"

// canWrite reports whether this user may write to path, without touching it.
func canWrite(path string) error {
	const writeOK = 2
	return syscall.Access(path, writeOK)
}
