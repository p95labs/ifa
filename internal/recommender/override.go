package recommender

import "time"

// WorkloadThresholds holds optional per-workload threshold overrides.
//
// Every field is a pointer. nil means "inherit from the global Thresholds";
// non-nil means "use this value instead of the global one". This lets an
// operator write only the fields they want to change without having to repeat
// the global defaults.
//
// Partial overrides compose: a batch workload can set only ttft_p95_ms without
// touching GPU or queue thresholds, and those will continue to come from the
// global configuration.
type WorkloadThresholds struct {
	SustainFor           *time.Duration
	StaleAfter           *time.Duration
	QueueWaitingRequests *float64
	GPUUtilHighPct       *float64
	GPUUtilLowPct        *float64
	GPUMemoryHighPct     *float64
	KVCacheHighPct       *float64
	PreemptionsPerSec    *float64
	TTFTP95Ms            *float64
	E2EP95Ms             *float64
	QueueShareOfTTFTPct  *float64
	TailRatioP99P95      *float64
	TokensPerSecondLow   *float64
	PrefixCacheHitLowPct *float64
	ErrorRatePct         *float64
	AbortRatePct         *float64
}

// Merge returns a copy of base with every non-nil field in w applied.
// The result is always a complete Thresholds value: nil fields in w leave the
// corresponding field in base unchanged.
func (w WorkloadThresholds) Merge(base Thresholds) Thresholds {
	t := base // copy — Thresholds contains only value types
	if w.SustainFor != nil {
		t.SustainFor = *w.SustainFor
	}
	if w.StaleAfter != nil {
		t.StaleAfter = *w.StaleAfter
	}
	if w.QueueWaitingRequests != nil {
		t.QueueWaitingRequests = *w.QueueWaitingRequests
	}
	if w.GPUUtilHighPct != nil {
		t.GPUUtilHighPct = *w.GPUUtilHighPct
	}
	if w.GPUUtilLowPct != nil {
		t.GPUUtilLowPct = *w.GPUUtilLowPct
	}
	if w.GPUMemoryHighPct != nil {
		t.GPUMemoryHighPct = *w.GPUMemoryHighPct
	}
	if w.KVCacheHighPct != nil {
		t.KVCacheHighPct = *w.KVCacheHighPct
	}
	if w.PreemptionsPerSec != nil {
		t.PreemptionsPerSec = *w.PreemptionsPerSec
	}
	if w.TTFTP95Ms != nil {
		t.TTFTP95Ms = *w.TTFTP95Ms
	}
	if w.E2EP95Ms != nil {
		t.E2EP95Ms = *w.E2EP95Ms
	}
	if w.QueueShareOfTTFTPct != nil {
		t.QueueShareOfTTFTPct = *w.QueueShareOfTTFTPct
	}
	if w.TailRatioP99P95 != nil {
		t.TailRatioP99P95 = *w.TailRatioP99P95
	}
	if w.TokensPerSecondLow != nil {
		t.TokensPerSecondLow = *w.TokensPerSecondLow
	}
	if w.PrefixCacheHitLowPct != nil {
		t.PrefixCacheHitLowPct = *w.PrefixCacheHitLowPct
	}
	if w.ErrorRatePct != nil {
		t.ErrorRatePct = *w.ErrorRatePct
	}
	if w.AbortRatePct != nil {
		t.AbortRatePct = *w.AbortRatePct
	}
	return t
}

// ThresholdFunc returns the effective Thresholds for a workload identified by
// its key (namespace/workload). The engine calls it once per workload per
// Analyze call, so callers that need per-workload overrides only have to
// supply a lookup function; callers that want global thresholds for all
// workloads pass nil.
type ThresholdFunc func(key string) Thresholds
