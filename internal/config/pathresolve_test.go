// Author: xiaolicheng
package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompareSemverDescAndResolveBinary(t *testing.T) {
	if !compareSemverDesc("v22.1.0", "v20.20.2") {
		t.Fatal("expected v22.1.0 > v20.20.2")
	}
	if !compareSemverDesc("v20.20.2", "v20.9.1") {
		t.Fatal("expected v20.20.2 > v20.9.1 (numeric minor compare)")
	}
	if compareSemverDesc("v18.0.0", "v20.0.0") {
		t.Fatal("expected v18.0.0 < v20.0.0")
	}

	// Explicit path returned expanded unchanged
	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "my-cli")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ResolveBinary(fakeBin); got != fakeBin {
		t.Fatalf("explicit path mismatch: got %q want %q", got, fakeBin)
	}
	if got := EnrichedPATH(); !strings.Contains(got, "/usr/bin") {
		t.Fatalf("EnrichedPATH missing /usr/bin: %q", got)
	}
}

func TestResolveBinaryInDirsUnixAndWindows(t *testing.T) {
	dir := t.TempDir()

	// Non-executable file on Unix should be skipped, executable file picked.
	nonExec := filepath.Join(dir, "tool-noexec")
	if err := os.WriteFile(nonExec, []byte("noop"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveBinaryInDirs("tool-noexec", []string{dir}, false); got != "" {
		t.Fatalf("unix mode should ignore 0600 file, got %q", got)
	}

	execBin := filepath.Join(dir, "tool-unix")
	if err := os.WriteFile(execBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := resolveBinaryInDirs("tool-unix", []string{dir}, false); got != execBin {
		t.Fatalf("unix mode expected %q, got %q", execBin, got)
	}

	// Windows mode: NTFS files without POSIX +x bit must resolve .cmd npm shim and prefer .exe over .cmd.
	cmdShim := filepath.Join(dir, "lark-cli.cmd")
	if err := os.WriteFile(cmdShim, []byte("@echo off\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveBinaryInDirs("lark-cli", []string{dir}, true); got != cmdShim {
		t.Fatalf("windows mode expected .cmd shim %q, got %q", cmdShim, got)
	}

	// If both .exe and .cmd exist, .exe takes precedence.
	exeBin := filepath.Join(dir, "codex.exe")
	cmdBin := filepath.Join(dir, "codex.cmd")
	_ = os.WriteFile(cmdBin, []byte("@echo off\r\n"), 0o600)
	_ = os.WriteFile(exeBin, []byte("MZ"), 0o600)
	if got := resolveBinaryInDirs("codex", []string{dir}, true); got != exeBin {
		t.Fatalf("windows mode expected .exe precedence %q, got %q", exeBin, got)
	}

	// Explicit extension lookup on Windows.
	if got := resolveBinaryInDirs("codex.cmd", []string{dir}, true); got != cmdBin {
		t.Fatalf("windows explicit .cmd expected %q, got %q", cmdBin, got)
	}
}
