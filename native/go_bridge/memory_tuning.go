package main

import (
	"os"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"time"
)

const (
	defaultGoGCPercent                 = 35
	defaultGoMemoryLimitBytes   int64  = 48 << 20
	idleTrimMinReclaimableBytes uint64 = 1 << 20
	memoryTrimMinInterval              = 15 * time.Second
	forcedTrimMinInterval              = 1 * time.Second
	idleTrimCheckInterval              = 1 * time.Minute
	startupMemorySettleDelay           = 15 * time.Second
)

func init() {
	applyDefaultGoMemoryPolicy(os.Getenv, debug.SetGCPercent, debug.SetMemoryLimit)
}

func applyDefaultGoMemoryPolicy(
	getenv func(string) string,
	setGCPercent func(int) int,
	setMemoryLimit func(int64) int64,
) {
	if strings.TrimSpace(getenv("GOGC")) == "" {
		setGCPercent(defaultGoGCPercent)
	}
	if strings.TrimSpace(getenv("GOMEMLIMIT")) == "" {
		setMemoryLimit(defaultGoMemoryLimitBytes)
	}
}

func readReclaimableHeapBytes() uint64 {
	samples := []metrics.Sample{
		{Name: "/memory/classes/heap/free:bytes"},
		{Name: "/memory/classes/heap/unused:bytes"},
	}
	metrics.Read(samples)
	var total uint64
	for _, sample := range samples {
		if sample.Value.Kind() == metrics.KindUint64 {
			total += sample.Value.Uint64()
		}
	}
	return total
}

type memoryTrimmer struct {
	mu                 sync.Mutex
	nowFn              func() time.Time
	reclaimableBytesFn func() uint64
	freeOSMemoryFn     func()
	minInterval        time.Duration
	forcedMinInterval  time.Duration
	minReclaimable     uint64
	lastTrim           time.Time
}

func newMemoryTrimmer(
	nowFn func() time.Time,
	reclaimableBytesFn func() uint64,
	freeOSMemoryFn func(),
	minInterval time.Duration,
	forcedMinInterval time.Duration,
	minReclaimable uint64,
) *memoryTrimmer {
	return &memoryTrimmer{
		nowFn:              nowFn,
		reclaimableBytesFn: reclaimableBytesFn,
		freeOSMemoryFn:     freeOSMemoryFn,
		minInterval:        minInterval,
		forcedMinInterval:  forcedMinInterval,
		minReclaimable:     minReclaimable,
	}
}

func (t *memoryTrimmer) trimNow(force bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.nowFn()
	if !t.lastTrim.IsZero() && !now.Before(t.lastTrim) {
		elapsed := now.Sub(t.lastTrim)
		if force {
			if elapsed < t.forcedMinInterval {
				return false
			}
		} else if elapsed < t.minInterval {
			return false
		}
	}
	if !force && t.reclaimableBytesFn() < t.minReclaimable {
		return false
	}
	t.freeOSMemoryFn()
	t.lastTrim = t.nowFn()
	return true
}

// memoryTrimResult reports whether a host-requested trim returned memory to
// the OS or was suppressed by the trimmer's forced-trim guard.
func memoryTrimResult(trimmed bool) string {
	if trimmed {
		return "OK | trimmed"
	}
	return "OK | skipped"
}

var harmonyMemoryTrimmer = newMemoryTrimmer(
	time.Now,
	readReclaimableHeapBytes,
	debug.FreeOSMemory,
	memoryTrimMinInterval,
	forcedTrimMinInterval,
	idleTrimMinReclaimableBytes,
)
