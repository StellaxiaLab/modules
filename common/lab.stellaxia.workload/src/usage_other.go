//go:build !windows && !linux

package main

import "time"

func processUsage(int) (time.Duration, uint64, error) { return 0, 0, errUsageUnavailable }
