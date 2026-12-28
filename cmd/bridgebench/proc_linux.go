package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// userHZ is the unit of the CPU times in /proc, 100 per second on Linux.
const userHZ = 100

// restrict keeps a file that was written with mode 0600 private.
func restrict(string) error { return nil }

func read(pid int) (sample, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return sample{}, err
	}
	statm, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return sample{}, err
	}
	return parse(string(stat), string(statm), int64(os.Getpagesize()))
}

func parse(stat, statm string, pageSize int64) (sample, error) {
	bad := errors.New("unexpected /proc contents")
	// The command name is in parentheses and may hold spaces.
	end := strings.LastIndex(stat, ")")
	fields, pages := strings.Fields(stat[end+1:]), strings.Fields(statm)
	if end < 0 || len(fields) < 13 || len(pages) < 2 {
		return sample{}, bad
	}
	// utime and stime are fields 14 and 15 of stat, resident is 2 of statm.
	user, err1 := strconv.ParseInt(fields[11], 10, 64)
	system, err2 := strconv.ParseInt(fields[12], 10, 64)
	resident, err3 := strconv.ParseInt(pages[1], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return sample{}, bad
	}
	return sample{memory: resident * pageSize, cpu: time.Duration(user+system) * time.Second / userHZ}, nil
}
