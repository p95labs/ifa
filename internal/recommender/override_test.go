package recommender

import (
	"testing"
	"time"

	"github.com/p95labs/ifa/internal/telemetry"
)

func ptr[T any](v T) *T { return &v }

func TestWorkloadThresholds_Merge_AllNil(t *testing.T) {
	base := DefaultThresholds()
	var w WorkloadThresholds // all nil
	got := w.Merge(base)
	if got != base {
		t.Errorf("empty override should return base unchanged\ngot  %+v\nwant %+v", got, base)
	}
}

func TestWorkloadThresholds_Merge_SingleField(t *testing.T) {
	base := DefaultThresholds()
	w := WorkloadThresholds{TTFTP95Ms: ptr(5000.0)}
	got := w.Merge(base)
	if got.TTFTP95Ms != 5000 {
		t.Errorf("TTFTP95Ms = %.0f, want 5000", got.TTFTP95Ms)
	}
	// All other fields must be unchanged.
	base.TTFTP95Ms = 5000
	if got != base {
		t.Errorf("non-overridden fields changed: got %+v, want %+v", got, base)
	}
}

func TestWorkloadThresholds_Merge_AllFields(t *testing.T) {
	base := DefaultThresholds()
	d := 10 * time.Second
	e := 90 * time.Second
	w := WorkloadThresholds{
		SustainFor:           &d,
		StaleAfter:           &e,
		QueueWaitingRequests: ptr(16.0),
		GPUUtilHighPct:       ptr(90.0),
		GPUUtilLowPct:        ptr(40.0),
		GPUMemoryHighPct:     ptr(95.0),
		KVCacheHighPct:       ptr(85.0),
		PreemptionsPerSec:    ptr(0.05),
		TTFTP95Ms:            ptr(2000.0),
		E2EP95Ms:             ptr(20000.0),
		QueueShareOfTTFTPct:  ptr(60.0),
		TailRatioP99P95:      ptr(2.0),
		TokensPerSecondLow:   ptr(100.0),
		PrefixCacheHitLowPct: ptr(20.0),
		ErrorRatePct:         ptr(5.0),
		AbortRatePct:         ptr(10.0),
	}
	got := w.Merge(base)
	if got.SustainFor != d {
		t.Errorf("SustainFor = %s, want %s", got.SustainFor, d)
	}
	if got.TTFTP95Ms != 2000 {
		t.Errorf("TTFTP95Ms = %.0f, want 2000", got.TTFTP95Ms)
	}
	if got.GPUUtilHighPct != 90 {
		t.Errorf("GPUUtilHighPct = %.0f, want 90", got.GPUUtilHighPct)
	}
	if got.QueueWaitingRequests != 16 {
		t.Errorf("QueueWaitingRequests = %.0f, want 16", got.QueueWaitingRequests)
	}
}

func TestWorkloadThresholds_Merge_BaseCopied(t *testing.T) {
	// Merge must not modify the base in place.
	base := DefaultThresholds()
	original := base.TTFTP95Ms
	w := WorkloadThresholds{TTFTP95Ms: ptr(9999.0)}
	_ = w.Merge(base)
	if base.TTFTP95Ms != original {
		t.Errorf("Merge modified base: TTFTP95Ms changed from %.0f to %.0f", original, base.TTFTP95Ms)
	}
}

func TestWorkloadThresholds_MergedResult_Validates(t *testing.T) {
	base := DefaultThresholds()
	w := WorkloadThresholds{
		GPUUtilHighPct: ptr(70.0),
		GPUUtilLowPct:  ptr(30.0),
		TTFTP95Ms:      ptr(2000.0),
	}
	merged := w.Merge(base)
	if err := merged.Validate(); err != nil {
		t.Errorf("valid override produces invalid merged thresholds: %v", err)
	}
}

func TestWorkloadThresholds_Merge_InvalidAfterOverride(t *testing.T) {
	// An override that inverts the GPU bands should fail validation after merge.
	base := DefaultThresholds()
	w := WorkloadThresholds{
		GPUUtilHighPct: ptr(20.0), // below the base GPUUtilLowPct of 35
	}
	merged := w.Merge(base)
	if err := merged.Validate(); err == nil {
		t.Error("expected validation error for inverted GPU bands, got nil")
	}
}

func TestEngine_Analyze_PerWorkloadThresholds(t *testing.T) {
	// A workload at TTFT=32 000 ms fires IFA-LAT-002 with the global 1 000 ms
	// threshold but must NOT fire when the per-workload threshold is 50 000 ms.
	th := testThresholds()

	// Build a window where TTFT p95 is steadily above 1 000 ms.
	window := series(13, 5*time.Second, func(s *telemetry.Snapshot) {
		s.TTFTP95Ms = telemetry.Observed(32000)
		s.QueueTimeP95Ms = telemetry.Observed(1000)
	})

	eng := NewEngine(th)
	eng.now = func() time.Time { return epoch }
	latest := window[len(window)-1]

	// With global thresholds: IFA-LAT-002 fires (or at least some LAT rule).
	globalRecs := eng.Analyze([]telemetry.Snapshot{latest},
		func(string) []telemetry.Snapshot { return window }, nil)
	foundLAT := false
	for _, r := range globalRecs {
		if r.Code == string(CodeTTFTPrefillBound) || r.Code == string(CodeTTFTAdmissionBound) {
			foundLAT = true
		}
	}
	if !foundLAT {
		t.Error("global thresholds: expected a TTFT finding, got none")
	}

	// With per-workload threshold TTFT=50 000 ms: no TTFT finding.
	overrideFn := func(key string) Thresholds {
		over := WorkloadThresholds{TTFTP95Ms: ptr(50000.0)}
		return over.Merge(th)
	}
	overrideRecs := eng.Analyze([]telemetry.Snapshot{latest},
		func(string) []telemetry.Snapshot { return window }, overrideFn)
	for _, r := range overrideRecs {
		if r.Code == string(CodeTTFTPrefillBound) || r.Code == string(CodeTTFTAdmissionBound) {
			t.Errorf("per-workload override raised TTFT threshold to 50 000 ms but %s still fired", r.Code)
		}
	}
}

func TestEngine_Analyze_PerWorkloadThresholds_FiredWithStricter(t *testing.T) {
	// A workload at TTFT=800 ms is below the global 1 000 ms threshold and
	// does NOT fire by default, but must fire when overridden to 500 ms.
	th := testThresholds()

	window := series(13, 5*time.Second, func(s *telemetry.Snapshot) {
		s.TTFTP95Ms = telemetry.Observed(800)
		s.QueueTimeP95Ms = telemetry.Observed(50)
	})

	eng := NewEngine(th)
	eng.now = func() time.Time { return epoch }
	latest := window[len(window)-1]

	// Global thresholds (1 000 ms): no TTFT finding.
	globalRecs := eng.Analyze([]telemetry.Snapshot{latest},
		func(string) []telemetry.Snapshot { return window }, nil)
	for _, r := range globalRecs {
		if r.Code == string(CodeTTFTPrefillBound) || r.Code == string(CodeTTFTAdmissionBound) {
			t.Errorf("global thresholds: unexpected TTFT finding %s for 800 ms latency", r.Code)
		}
	}

	// Per-workload threshold 500 ms: IFA-LAT-002 fires.
	overrideFn := func(key string) Thresholds {
		over := WorkloadThresholds{TTFTP95Ms: ptr(500.0)}
		return over.Merge(th)
	}
	overrideRecs := eng.Analyze([]telemetry.Snapshot{latest},
		func(string) []telemetry.Snapshot { return window }, overrideFn)
	foundLAT := false
	for _, r := range overrideRecs {
		if r.Code == string(CodeTTFTPrefillBound) || r.Code == string(CodeTTFTAdmissionBound) {
			foundLAT = true
		}
	}
	if !foundLAT {
		t.Error("per-workload override lowered TTFT threshold to 500 ms: expected a TTFT finding, got none")
	}
}
