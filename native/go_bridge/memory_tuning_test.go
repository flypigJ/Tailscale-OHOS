package main

import (
	"testing"
	"time"
)

func TestApplyDefaultGoMemoryPolicySetsDefaultsWhenUnset(t *testing.T) {
	gotGC := -1
	gotLimit := int64(-1)
	applyDefaultGoMemoryPolicy(
		func(key string) string {
			if key == "GOGC" || key == "GOMEMLIMIT" {
				return "   "
			}
			return ""
		},
		func(percent int) int {
			gotGC = percent
			return 100
		},
		func(limit int64) int64 {
			gotLimit = limit
			return -1
		},
	)
	if gotGC != defaultGoGCPercent {
		t.Fatalf("got GOGC=%d, want %d", gotGC, defaultGoGCPercent)
	}
	if gotLimit != defaultGoMemoryLimitBytes {
		t.Fatalf("got GOMEMLIMIT=%d, want %d", gotLimit, defaultGoMemoryLimitBytes)
	}
}

func TestApplyDefaultGoMemoryPolicyRespectsExistingEnv(t *testing.T) {
	gcCalled := false
	limitCalled := false
	applyDefaultGoMemoryPolicy(
		func(key string) string {
			if key == "GOGC" {
				return "100"
			}
			if key == "GOMEMLIMIT" {
				return "64MiB"
			}
			return ""
		},
		func(int) int {
			gcCalled = true
			return 100
		},
		func(int64) int64 {
			limitCalled = true
			return -1
		},
	)
	if gcCalled || limitCalled {
		t.Fatalf("overwrote explicit env vars: gcCalled=%v limitCalled=%v", gcCalled, limitCalled)
	}
}

func TestMemoryTrimmerThresholdCooldownAndForce(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	reclaimable := idleTrimMinReclaimableBytes - 1
	freeCalls := 0
	trimmer := newMemoryTrimmer(
		func() time.Time { return now },
		func() uint64 { return reclaimable },
		func() { freeCalls++ },
		15*time.Second,
		1*time.Second,
		idleTrimMinReclaimableBytes,
	)

	if trimmer.trimNow(false) {
		t.Fatal("non-forced trim ran below threshold")
	}
	if freeCalls != 0 {
		t.Fatalf("freeCalls=%d, want 0", freeCalls)
	}

	reclaimable = idleTrimMinReclaimableBytes
	if !trimmer.trimNow(false) {
		t.Fatal("non-forced trim skipped at threshold")
	}
	if freeCalls != 1 {
		t.Fatalf("freeCalls=%d, want 1", freeCalls)
	}

	now = now.Add(14 * time.Second)
	if trimmer.trimNow(false) {
		t.Fatal("non-forced trim bypassed 15s cooldown")
	}

	now = now.Add(1 * time.Second)
	if !trimmer.trimNow(false) {
		t.Fatal("non-forced trim stayed blocked after cooldown")
	}
	if freeCalls != 2 {
		t.Fatalf("freeCalls=%d, want 2", freeCalls)
	}

	// Backward clock jump must not permanently wedge future trims.
	now = now.Add(-60 * time.Second)
	if !trimmer.trimNow(false) {
		t.Fatal("backward clock jump wedged non-forced trim")
	}
	if freeCalls != 3 {
		t.Fatalf("freeCalls=%d, want 3", freeCalls)
	}

	// Force ignores reclaimable threshold and non-forced cooldown, but obeys 1s guard.
	reclaimable = 0
	if trimmer.trimNow(true) {
		t.Fatal("forced trim bypassed 1s forced guard")
	}
	now = now.Add(1 * time.Second)
	if !trimmer.trimNow(true) {
		t.Fatal("forced trim did not run after 1s guard")
	}
	if freeCalls != 4 {
		t.Fatalf("freeCalls=%d, want 4", freeCalls)
	}
}

func TestMemoryTrimResultReportsHostTrimOutcome(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	reclaimable := uint64(0)
	trimmer := newMemoryTrimmer(
		func() time.Time { return now },
		func() uint64 { return reclaimable },
		func() {},
		15*time.Second,
		1*time.Second,
		idleTrimMinReclaimableBytes,
	)
	if got := memoryTrimResult(trimmer.trimNow(false)); got != "OK | skipped" {
		t.Fatalf("non-forced trim below threshold = %q, want skipped", got)
	}
	if got := memoryTrimResult(trimmer.trimNow(true)); got != "OK | trimmed" {
		t.Fatalf("first host trim = %q, want trimmed", got)
	}
	if got := memoryTrimResult(trimmer.trimNow(true)); got != "OK | skipped" {
		t.Fatalf("repeated host trim within guard = %q, want skipped", got)
	}
}

func TestReadReclaimableHeapBytes(t *testing.T) {
	_ = readReclaimableHeapBytes()
}
