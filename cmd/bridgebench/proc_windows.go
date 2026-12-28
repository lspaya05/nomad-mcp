package main

import (
	"fmt"
	"os/exec"
	"os/user"
	"syscall"
	"time"
	"unsafe"
)

var getProcessMemoryInfo = syscall.NewLazyDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

// memoryCounters mirrors PROCESS_MEMORY_COUNTERS.
type memoryCounters struct {
	size, pageFaults                 uint32
	peakWorkingSet, workingSet       uintptr
	quotaPeakPaged, quotaPaged       uintptr
	quotaPeakNonPaged, quotaNonPaged uintptr
	pagefile, peakPagefile           uintptr
}

const processQueryLimitedInformation = 0x1000

// restrict leaves a file to the current user, as the bridge requires of its
// token file. A temporary folder may let others read.
func restrict(path string) error {
	me, err := user.Current()
	if err != nil {
		return err
	}
	if out, err := exec.Command("icacls", path, "/inheritance:r", "/grant:r", "*"+me.Uid+":F").CombinedOutput(); err != nil {
		return fmt.Errorf("icacls: %w: %s", err, out)
	}
	return nil
}

func read(pid int) (sample, error) {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return sample{}, err
	}
	defer syscall.CloseHandle(h)
	var created, exited, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return sample{}, err
	}
	m := memoryCounters{}
	m.size = uint32(unsafe.Sizeof(m))
	if ok, _, err := getProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&m)), uintptr(m.size)); ok == 0 {
		return sample{}, err
	}
	// A Filetime counts 100 ns steps.
	ticks := func(f syscall.Filetime) int64 { return int64(f.HighDateTime)<<32 | int64(f.LowDateTime) }
	return sample{memory: int64(m.workingSet), cpu: time.Duration(ticks(kernel)+ticks(user)) * 100}, nil
}
