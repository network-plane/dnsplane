//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package main

// canWrite cannot be answered here without writing a file, so it reports no problem.
func canWrite(string) error { return nil }
