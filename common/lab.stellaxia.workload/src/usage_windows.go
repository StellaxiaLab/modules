//go:build windows

package main

import (
	"syscall"
	"time"
	"unsafe"
)

var (
	modKernel32              = syscall.NewLazyDLL("kernel32.dll")
	procGetProcessTimes      = modKernel32.NewProc("GetProcessTimes")
	procK32GetProcessMemInfo = modKernel32.NewProc("K32GetProcessMemoryInfo")
)

const processQueryLimitedInformation = 0x1000

// processMemoryCounters is PROCESS_MEMORY_COUNTERS.
type processMemoryCounters struct {
	cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

// processUsage reads the process' kernel+user time and its working set.
func processUsage(pid int) (time.Duration, uint64, error) {
	handle, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return 0, 0, err
	}
	defer syscall.CloseHandle(handle)
	var creation, exit, kernel, user syscall.Filetime
	if r, _, err := procGetProcessTimes.Call(uintptr(handle), uintptr(unsafe.Pointer(&creation)), uintptr(unsafe.Pointer(&exit)),
		uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user))); r == 0 {
		return 0, 0, err
	}
	ticks := func(f syscall.Filetime) int64 { return int64(f.HighDateTime)<<32 | int64(f.LowDateTime) }
	cpu := time.Duration(ticks(kernel)+ticks(user)) * 100
	var counters processMemoryCounters
	counters.cb = uint32(unsafe.Sizeof(counters))
	if r, _, err := procK32GetProcessMemInfo.Call(uintptr(handle), uintptr(unsafe.Pointer(&counters)), uintptr(counters.cb)); r == 0 {
		return 0, 0, err
	}
	return cpu, uint64(counters.WorkingSetSize), nil
}
