//go:build linux

package main

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

// clockTicks is USER_HZ, 100 on every Linux Terra runs on.
const clockTicks = 100

// processUsage reads utime+stime from /proc/<pid>/stat and resident pages
// from /proc/<pid>/statm.
func processUsage(pid int) (time.Duration, uint64, error) {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, err
	}
	cpu, err := parseStatCPU(string(stat))
	if err != nil {
		return 0, 0, err
	}
	statm, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/statm")
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(string(statm))
	if len(fields) < 2 {
		return 0, 0, errUsageUnavailable
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	return cpu, pages * uint64(os.Getpagesize()), nil
}

// parseStatCPU reads fields 14 (utime) and 15 (stime). The command name in
// field 2 may hold spaces and parentheses, so fields count from the last ')'.
func parseStatCPU(stat string) (time.Duration, error) {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, errors.New("malformed /proc stat")
	}
	fields := strings.Fields(stat[end+1:])
	// fields[0] is field 3 (state); utime is field 14 -> index 11.
	if len(fields) < 13 {
		return 0, errors.New("short /proc stat")
	}
	utime, err1 := strconv.ParseUint(fields[11], 10, 64)
	stime, err2 := strconv.ParseUint(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, errors.New("unreadable cpu times in /proc stat")
	}
	return time.Duration(utime+stime) * time.Second / clockTicks, nil
}
