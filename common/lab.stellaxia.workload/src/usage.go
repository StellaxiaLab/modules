package main

import (
	"errors"
	"math"
	"sync"
	"time"
)

// Usage is what one running program uses now (status.get usage, ADR-DR-004):
// cpu_percent is the share of one core since the previous reading (the first
// reading covers the time since the program started; 100 = one full core),
// rss_bytes its resident memory. A field the platform cannot measure is null.
// It measures the program's own process, not its children.
type Usage struct {
	CPUPercent *float64 `json:"cpu_percent"`
	RSSBytes   *uint64  `json:"rss_bytes"`
}

// errUsageUnavailable is a platform or process that cannot be measured.
var errUsageUnavailable = errors.New("usage cannot be measured here")

// usageReader reads one process's total CPU time so far and resident memory.
type usageReader func(pid int) (cpu time.Duration, rss uint64, err error)

type usageSample struct {
	at  time.Time
	cpu time.Duration
}

// usageSampler keeps the previous CPU reading per pid so cpu_percent is a
// rate, not a lifetime average.
type usageSampler struct {
	read usageReader
	now  func() time.Time

	mu   sync.Mutex
	last map[int]usageSample
}

func newUsageSampler(read usageReader) *usageSampler {
	return &usageSampler{read: read, now: time.Now, last: map[int]usageSample{}}
}

// measure answers pid's usage; startedAt bounds the first reading.
func (u *usageSampler) measure(pid int, startedAt time.Time) Usage {
	if u == nil || u.read == nil || pid <= 0 {
		return Usage{}
	}
	cpu, rss, err := u.read(pid)
	if err != nil {
		u.mu.Lock()
		delete(u.last, pid)
		u.mu.Unlock()
		return Usage{}
	}
	now := u.now()
	u.mu.Lock()
	previous, ok := u.last[pid]
	u.last[pid] = usageSample{at: now, cpu: cpu}
	u.mu.Unlock()
	if !ok {
		previous = usageSample{at: startedAt, cpu: 0}
	}
	usage := Usage{RSSBytes: &rss}
	if elapsed := now.Sub(previous.at); elapsed > 0 && cpu >= previous.cpu {
		percent := math.Round(float64(cpu-previous.cpu)/float64(elapsed)*1000) / 10
		usage.CPUPercent = &percent
	}
	return usage
}

// usageOf answers a status' usage: null while nothing runs.
func (s *service) usageOf(w *Workload) *Usage {
	if w == nil || w.Instance == nil || w.Status != StatusRunning {
		return nil
	}
	startedAt, err := time.Parse(time.RFC3339, w.Instance.StartedAt)
	if err != nil {
		startedAt = time.Now()
	}
	usage := s.usage.measure(w.Instance.PID, startedAt)
	return &usage
}
