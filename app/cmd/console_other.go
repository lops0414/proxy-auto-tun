//go:build !windows

package main

import (
	"fmt"
	"os"
)

// ensureConsole 非 Windows 平台始终有 stdout，按 CLI 可用处理。
func ensureConsole() bool { return true }

func hideAndFreeConsole() {}

func parentIsExplorer() bool { return false }

func showInfo(title, text string)  { fmt.Printf("%s: %s\n", title, text) }
func showError(title, text string) { fmt.Fprintf(os.Stderr, "%s: %s\n", title, text) }
