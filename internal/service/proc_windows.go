//go:build windows

// Author: xiaolicheng
package service

import (
	"errors"
	"os/exec"
	"strconv"
	"syscall"
)

const (
	winProcessQueryLimitedInfo = 0x1000
	winStillActive             = 259
)

func isPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(winProcessQueryLimitedInfo, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == winStillActive
}

func signalDrainPID(_ int) error {
	return errors.New("windows uses drain marker file")
}

func terminatePID(pid int) error {
	if pid <= 0 {
		return nil
	}
	return exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run()
}
