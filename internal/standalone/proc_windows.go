//go:build windows

// Author: xiaolicheng
package standalone

import (
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

const (
	createNoWindow           = 0x08000000
	belowNormalPriorityClass = 0x00004000

	processSetQuota   = 0x0100
	processTerminate  = 0x0001
	jobObjExtLimitInf = 9
	jobKillOnJobClose = 0x00002000
)

var (
	modKernel32Proc            = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW       = modKernel32Proc.NewProc("CreateJobObjectW")
	procSetInformationJobObj   = modKernel32Proc.NewProc("SetInformationJobObject")
	procAssignProcessToJobObj  = modKernel32Proc.NewProc("AssignProcessToJobObject")
	procTerminateJobObject     = modKernel32Proc.NewProc("TerminateJobObject")
	procOpenProcessJob         = modKernel32Proc.NewProc("OpenProcess")
	procCloseHandleJob         = modKernel32Proc.NewProc("CloseHandle")
	windowsJobHandles          sync.Map // pid(int) -> syscall.Handle
)

type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

func configureCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow | belowNormalPriorityClass,
	}
}

func attachProcessGuard(cmd *exec.Cmd) func() {
	if cmd == nil || cmd.Process == nil {
		return func() {}
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return func() {}
	}
	jobH, _, _ := procCreateJobObjectW.Call(0, 0)
	if jobH == 0 {
		return func() {}
	}
	var info jobObjectExtendedLimitInformation
	info.BasicLimitInformation.LimitFlags = jobKillOnJobClose
	r1, _, _ := procSetInformationJobObj.Call(
		jobH,
		uintptr(jobObjExtLimitInf),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if r1 == 0 {
		_, _, _ = procCloseHandleJob.Call(jobH)
		return func() {}
	}
	procH, _, _ := procOpenProcessJob.Call(uintptr(processSetQuota|processTerminate), 0, uintptr(uint32(pid)))
	if procH == 0 {
		_, _, _ = procCloseHandleJob.Call(jobH)
		return func() {}
	}
	assigned, _, _ := procAssignProcessToJobObj.Call(jobH, procH)
	_, _, _ = procCloseHandleJob.Call(procH)
	if assigned == 0 {
		_, _, _ = procCloseHandleJob.Call(jobH)
		return func() {}
	}
	windowsJobHandles.Store(pid, syscall.Handle(jobH))
	return func() {
		if v, ok := windowsJobHandles.LoadAndDelete(pid); ok {
			if h, ok := v.(syscall.Handle); ok && h != 0 {
				_, _, _ = procCloseHandleJob.Call(uintptr(h))
			}
		}
	}
}

func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if v, ok := windowsJobHandles.LoadAndDelete(pid); ok {
		if h, ok := v.(syscall.Handle); ok && h != 0 {
			_, _, _ = procTerminateJobObject.Call(uintptr(h), 1)
			_, _, _ = procCloseHandleJob.Call(uintptr(h))
			return
		}
	}
	_ = cmd.Process.Kill()
}
