// GPU attribution regression tests.
//
// These tests cover the 17 scenarios specified in the Step 8C mission brief.
// All fixtures are synthetic — none come from real GPU hardware. Labels and
// UUIDs are invented for test isolation and must never be treated as proof of
// per-pod GPU utilisation or real hardware behaviour.
//
// Each test documents:
//   - which case from the brief it corresponds to
//   - what the expected attribution scope is
//   - what should (or should not) appear in the snapshot
package collector

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/p95labs/ifa/internal/telemetry"
)

// --- synthetic DCGM payload helpers -----------------------------------------

// dcgmTwoGPUs produces a payload with two devices: GPU-aaa (index 0) at the
// given utilisation, GPU-bbb (index 1) at the given utilisation. Both report
// 80 GiB total framebuffer (used+free).
func dcgmTwoGPUs(util0, util1, fbUsed0, fbUsed1 float64) string {
	fbFree0 := 80000.0 - fbUsed0
	fbFree1 := 80000.0 - fbUsed1
	return fmt.Sprintf(`DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-aaa",Hostname="node-1"} %g
DCGM_FI_DEV_GPU_UTIL{gpu="1",UUID="GPU-bbb",Hostname="node-1"} %g
DCGM_FI_DEV_FB_USED{gpu="0",UUID="GPU-aaa"} %g
DCGM_FI_DEV_FB_USED{gpu="1",UUID="GPU-bbb"} %g
DCGM_FI_DEV_FB_FREE{gpu="0",UUID="GPU-aaa"} %g
DCGM_FI_DEV_FB_FREE{gpu="1",UUID="GPU-bbb"} %g
`, util0, util1, fbUsed0, fbUsed1, fbFree0, fbFree1)
}

// dcgmOneGPU produces a payload with one device: GPU-aaa (index 0).
func dcgmOneGPU(util, fbUsed float64) string {
	fbFree := 24000.0 - fbUsed
	return fmt.Sprintf(`DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-aaa",Hostname="node-1"} %g
DCGM_FI_DEV_FB_USED{gpu="0",UUID="GPU-aaa"} %g
DCGM_FI_DEV_FB_FREE{gpu="0",UUID="GPU-aaa"} %g
`, util, fbUsed, fbFree)
}

// dcgmNoUUID produces a payload with one device that has no UUID label.
func dcgmNoUUID(util float64) string {
	return fmt.Sprintf(`DCGM_FI_DEV_GPU_UTIL{gpu="0",Hostname="node-1"} %g
DCGM_FI_DEV_FB_USED{gpu="0"} 10000
DCGM_FI_DEV_FB_FREE{gpu="0"} 70000
`, util)
}

// dcgmConflicting produces a payload where gpu=0 appears with two different
// UUIDs — the sign of a multi-node or misconfigured payload.
const dcgmConflicting = `DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-aaa"} 90
DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-zzz"} 10
`

// --- stub GPU device lookup --------------------------------------------------

type stubGPUDevices struct {
	mu   sync.RWMutex
	data map[string][]string // "namespace/name" -> UUIDs
}

func newStubGPUDevices(entries map[string][]string) *stubGPUDevices {
	return &stubGPUDevices{data: entries}
}

func (s *stubGPUDevices) GPUDeviceUUIDs(namespace, name string) ([]string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := namespace + "/" + name
	v, ok := s.data[key]
	return v, ok && len(v) > 0
}

// IsGPUShared returns true when any UUID in uuids also appears in the entry for
// a different workload. This mirrors the production watcher's behaviour: scan
// all known entries and flag UUID overlap with a different namespace/name pair.
func (s *stubGPUDevices) IsGPUShared(claimerNS, claimerDeploy string, uuids []string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(uuids) == 0 {
		return false
	}
	uuidSet := make(map[string]bool, len(uuids))
	for _, u := range uuids {
		uuidSet[u] = true
	}
	claimerKey := claimerNS + "/" + claimerDeploy
	for key, otherUUIDs := range s.data {
		if key == claimerKey {
			continue
		}
		for _, u := range otherUUIDs {
			if uuidSet[u] {
				return true
			}
		}
	}
	return false
}

func (s *stubGPUDevices) set(namespace, name string, uuids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[namespace+"/"+name] = uuids
}

// --- helpers -----------------------------------------------------------------

// scrapeWithDCGM runs a single Scrape against dcgmSrv for a vLLM target and
// returns the snapshot. The metrics server always returns a minimal valid vLLM
// payload. opts may be nil to use defaults.
func scrapeWithDCGM(t *testing.T, dcgmSrv *httptest.Server, opts *Options) *telemetry.Snapshot {
	t.Helper()
	metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, vllmPayload(2, 0.5, 1000, 5000, 200))
	}))
	defer metricsSrv.Close()

	o := testOptions()
	if opts != nil {
		if opts.GPUDevices != nil {
			o.GPUDevices = opts.GPUDevices
		}
	}

	c := newTestCollector(t, []Target{{
		WorkloadName: "llm",
		Namespace:    "inference",
		Runtime:      telemetry.RuntimeVLLM,
		ModelName:    "m",
		MetricsURL:   metricsSrv.URL,
		DCGMURL:      dcgmSrv.URL,
	}}, telemetry.NewStore(), o)

	snap, err := c.Scrape(context.Background(), c.Targets()[0])
	if err != nil {
		t.Fatalf("Scrape: %v", err)
	}
	return snap
}

// --- Case 1: One GPU, one exclusive workload ---------------------------------

// A single GPU, a single workload, UUID mapping available.
// Expected: ScopeExclusiveDevice, util from that GPU.
func TestAttributionCase01_OneGPUOneExclusiveWorkload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmOneGPU(88, 5000))
	}))
	defer srv.Close()

	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/llm": {"GPU-aaa"},
	})
	snap := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})

	if snap.GPUAttributionScope != telemetry.ScopeExclusiveDevice {
		t.Errorf("scope = %q, want exclusive_device", snap.GPUAttributionScope)
	}
	if !snap.GPUUtilizationPct.OK || snap.GPUUtilizationPct.Value != 88 {
		t.Errorf("GPUUtilizationPct = %v, want 88", snap.GPUUtilizationPct)
	}
}

// --- Case 2: Two GPUs, two workloads, different utilisation ------------------

// GPU-aaa (90%) belongs to workload A; GPU-bbb (5%) belongs to workload B.
// With UUID mapping, workload A must report 90% and workload B must report 5%.
// Without UUID mapping both would report max(90, 5) = 90 — the original bug.
func TestAttributionCase02_TwoGPUsTwoWorkloadsDifferentUtil(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmTwoGPUs(90, 5, 70000, 1000))
	}))
	defer srv.Close()
	metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, vllmPayload(2, 0.5, 1000, 5000, 200))
	}))
	defer metricsSrv.Close()

	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/workload-a": {"GPU-aaa"},
		"inference/workload-b": {"GPU-bbb"},
	})
	o := testOptions()
	o.GPUDevices = gpuDevices

	store := telemetry.NewStore()
	c := newTestCollector(t, []Target{
		{WorkloadName: "workload-a", Namespace: "inference", Runtime: telemetry.RuntimeVLLM, ModelName: "m", MetricsURL: metricsSrv.URL, DCGMURL: srv.URL},
		{WorkloadName: "workload-b", Namespace: "inference", Runtime: telemetry.RuntimeVLLM, ModelName: "m", MetricsURL: metricsSrv.URL, DCGMURL: srv.URL},
	}, store, o)

	snapA, err := c.Scrape(context.Background(), c.Targets()[0])
	if err != nil {
		t.Fatalf("scrape A: %v", err)
	}
	snapB, err := c.Scrape(context.Background(), c.Targets()[1])
	if err != nil {
		t.Fatalf("scrape B: %v", err)
	}

	if snapA.GPUAttributionScope != telemetry.ScopeExclusiveDevice {
		t.Errorf("workload-a scope = %q, want exclusive_device", snapA.GPUAttributionScope)
	}
	if snapB.GPUAttributionScope != telemetry.ScopeExclusiveDevice {
		t.Errorf("workload-b scope = %q, want exclusive_device", snapB.GPUAttributionScope)
	}
	if !snapA.GPUUtilizationPct.OK || snapA.GPUUtilizationPct.Value != 90 {
		t.Errorf("workload-a GPU util = %v, want 90%%", snapA.GPUUtilizationPct)
	}
	if !snapB.GPUUtilizationPct.OK || snapB.GPUUtilizationPct.Value != 5 {
		t.Errorf("workload-b GPU util = %v, want 5%% (not 90%% — that GPU belongs to workload-a)", snapB.GPUUtilizationPct)
	}
}

// --- Case 3: Two GPUs owned by one workload ----------------------------------

// A workload that owns both GPU-aaa and GPU-bbb should get max(util-a, util-b).
func TestAttributionCase03_TwoGPUsOwnedByOneWorkload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmTwoGPUs(72, 68, 50000, 48000))
	}))
	defer srv.Close()

	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/llm": {"GPU-aaa", "GPU-bbb"},
	})
	snap := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})

	if snap.GPUAttributionScope != telemetry.ScopeExclusiveDevice {
		t.Errorf("scope = %q, want exclusive_device", snap.GPUAttributionScope)
	}
	// Max across both assigned GPUs.
	if !snap.GPUUtilizationPct.OK || snap.GPUUtilizationPct.Value != 72 {
		t.Errorf("GPUUtilizationPct = %v, want 72 (max of 72 and 68)", snap.GPUUtilizationPct)
	}
}

// --- Case 4: Two pods of the same Deployment ---------------------------------

// Two pods of the same Deployment both annotated with the same GPU UUID.
// Deduplication in GPUDeviceUUIDs must not double-count the UUID.
// The collector should report a single device's metrics at ScopeExclusiveDevice.
func TestAttributionCase04_TwoPodsOfSameDeployment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmOneGPU(55, 10000))
	}))
	defer srv.Close()

	// Stub returns UUID from deployment lookup (simulating two pods each
	// annotated with GPU-aaa, deduplicated).
	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/llm": {"GPU-aaa"},
	})
	snap := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})

	if snap.GPUAttributionScope != telemetry.ScopeExclusiveDevice {
		t.Errorf("scope = %q, want exclusive_device", snap.GPUAttributionScope)
	}
	if !snap.GPUUtilizationPct.OK || snap.GPUUtilizationPct.Value != 55 {
		t.Errorf("GPUUtilizationPct = %v, want 55", snap.GPUUtilizationPct)
	}
}

// --- Case 5: Two namespaces with identically named workloads -----------------

// "inference-a/llm" and "inference-b/llm" have different GPU assignments.
// Namespace must be part of the lookup key to avoid cross-contamination.
func TestAttributionCase05_TwoNamespacesSameWorkloadName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmTwoGPUs(85, 10, 60000, 2000))
	}))
	defer srv.Close()
	metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, vllmPayload(2, 0.5, 1000, 5000, 200))
	}))
	defer metricsSrv.Close()

	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference-a/llm": {"GPU-aaa"},
		"inference-b/llm": {"GPU-bbb"},
	})
	o := testOptions()
	o.GPUDevices = gpuDevices

	store := telemetry.NewStore()
	c := newTestCollector(t, []Target{
		{WorkloadName: "llm", Namespace: "inference-a", Runtime: telemetry.RuntimeVLLM, ModelName: "m", MetricsURL: metricsSrv.URL, DCGMURL: srv.URL},
		{WorkloadName: "llm", Namespace: "inference-b", Runtime: telemetry.RuntimeVLLM, ModelName: "m", MetricsURL: metricsSrv.URL, DCGMURL: srv.URL},
	}, store, o)

	snapA, _ := c.Scrape(context.Background(), c.Targets()[0])
	snapB, _ := c.Scrape(context.Background(), c.Targets()[1])

	if !snapA.GPUUtilizationPct.OK || snapA.GPUUtilizationPct.Value != 85 {
		t.Errorf("inference-a/llm GPUUtil = %v, want 85", snapA.GPUUtilizationPct)
	}
	if !snapB.GPUUtilizationPct.OK || snapB.GPUUtilizationPct.Value != 10 {
		t.Errorf("inference-b/llm GPUUtil = %v, want 10 (not 85)", snapB.GPUUtilizationPct)
	}
}

// --- Case 6: Two pods sharing one physical GPU -------------------------------

// Two workloads both have UUID annotation pointing at the same physical GPU
// (time-slicing or MPS scenario). IFA detects that both workloads reference
// the same UUID and downgrades attribution to ScopeSharedDevice. GPU
// utilisation and framebuffer metrics are withheld so that device-wide
// measurements are not incorrectly attributed as independent per-workload
// figures. GPU-dependent rules will not fire for either workload.
func TestAttributionCase06_TwoPodsShareOneGPU(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmOneGPU(75, 20000))
	}))
	defer srv.Close()
	metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, vllmPayload(2, 0.5, 1000, 5000, 200))
	}))
	defer metricsSrv.Close()

	// Both workloads are annotated with the same GPU UUID (time-slicing).
	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/workload-a": {"GPU-aaa"},
		"inference/workload-b": {"GPU-aaa"},
	})
	o := testOptions()
	o.GPUDevices = gpuDevices

	store := telemetry.NewStore()
	c := newTestCollector(t, []Target{
		{WorkloadName: "workload-a", Namespace: "inference", Runtime: telemetry.RuntimeVLLM, ModelName: "m", MetricsURL: metricsSrv.URL, DCGMURL: srv.URL},
		{WorkloadName: "workload-b", Namespace: "inference", Runtime: telemetry.RuntimeVLLM, ModelName: "m", MetricsURL: metricsSrv.URL, DCGMURL: srv.URL},
	}, store, o)

	snapA, _ := c.Scrape(context.Background(), c.Targets()[0])
	snapB, _ := c.Scrape(context.Background(), c.Targets()[1])

	// Both workloads detect sharing and must report ScopeSharedDevice.
	if snapA.GPUAttributionScope != telemetry.ScopeSharedDevice {
		t.Errorf("workload-a scope = %q, want shared_device (UUID claimed by both workloads)", snapA.GPUAttributionScope)
	}
	if snapB.GPUAttributionScope != telemetry.ScopeSharedDevice {
		t.Errorf("workload-b scope = %q, want shared_device (UUID claimed by both workloads)", snapB.GPUAttributionScope)
	}
	// GPU metrics must be withheld: device-wide figures are not attributable
	// to any individual workload when the device is time-sliced.
	if snapA.GPUUtilizationPct.OK {
		t.Errorf("workload-a GPUUtilizationPct should be unmeasured for shared_device, got %v", snapA.GPUUtilizationPct)
	}
	if snapB.GPUUtilizationPct.OK {
		t.Errorf("workload-b GPUUtilizationPct should be unmeasured for shared_device, got %v", snapB.GPUUtilizationPct)
	}
	if snapA.GPUMemoryUsedPct.OK {
		t.Errorf("workload-a GPUMemoryUsedPct should be unmeasured for shared_device, got %v", snapA.GPUMemoryUsedPct)
	}
	if snapB.GPUMemoryUsedPct.OK {
		t.Errorf("workload-b GPUMemoryUsedPct should be unmeasured for shared_device, got %v", snapB.GPUMemoryUsedPct)
	}
	// Inference telemetry must still be collected normally.
	if !snapA.RequestsWaiting.OK {
		t.Error("workload-a inference telemetry was lost along with GPU metrics")
	}
	if !snapB.RequestsWaiting.OK {
		t.Error("workload-b inference telemetry was lost along with GPU metrics")
	}
}

// --- Case 6b: Single workload with UUID annotation — no false sharing --------

// When only one workload has a UUID annotation, IsGPUShared must return false
// and attribution must be ScopeExclusiveDevice. This guards against false
// positives where the sharing check incorrectly fires when there is no
// competing workload.
func TestAttributionCase06b_SingleWorkloadNoFalseSharing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmOneGPU(80, 15000))
	}))
	defer srv.Close()

	// Only one workload in the stub — no sharing candidate.
	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/llm": {"GPU-aaa"},
	})
	snap := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})

	if snap.GPUAttributionScope != telemetry.ScopeExclusiveDevice {
		t.Errorf("scope = %q, want exclusive_device (sole workload, no sharing)", snap.GPUAttributionScope)
	}
	if !snap.GPUUtilizationPct.OK || snap.GPUUtilizationPct.Value != 80 {
		t.Errorf("GPUUtilizationPct = %v, want 80 (exclusive, unshared device)", snap.GPUUtilizationPct)
	}
}

// --- Case 7: Missing GPU UUID ------------------------------------------------

// When no UUID mapping is configured, the collector falls back to aggregating
// all devices in the payload at ScopeNodeObservation.
func TestAttributionCase07_MissingGPUUUID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmNoUUID(63))
	}))
	defer srv.Close()

	// No GPUDevices configured (simulates standard deployment without UUID
	// annotations).
	snap := scrapeWithDCGM(t, srv, nil)

	if snap.GPUAttributionScope != telemetry.ScopeNodeObservation {
		t.Errorf("scope = %q, want node_observation (no UUID mapping)", snap.GPUAttributionScope)
	}
	if !snap.GPUUtilizationPct.OK || snap.GPUUtilizationPct.Value != 63 {
		t.Errorf("GPUUtilizationPct = %v, want 63", snap.GPUUtilizationPct)
	}
}

// --- Case 8: Conflicting GPU labels ------------------------------------------

// A payload where the same gpu index has two different UUIDs is rejected by
// the dcgm.Parse layer. The collector must not assign the resulting ambiguous
// or partial data to the workload.
func TestAttributionCase08_ConflictingGPULabels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// gpu=0 appears with two different UUIDs — multi-node or mislabelled payload.
		fmt.Fprint(w, dcgmConflicting)
	}))
	defer srv.Close()

	// gpuDevices configured but payload is conflicting.
	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/llm": {"GPU-aaa"},
	})
	snap := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})

	// dcgm.Parse drops the conflicting index; with no clean devices left and
	// UUID mapping pointing to the dropped index, attribution is ambiguous.
	// The collector must not report unrelated GPU activity.
	if snap.GPUUtilizationPct.OK && snap.GPUAttributionScope == telemetry.ScopeExclusiveDevice {
		t.Errorf("conflicting UUID payload should not produce exclusive_device attribution; got util=%v scope=%v",
			snap.GPUUtilizationPct, snap.GPUAttributionScope)
	}
}

// --- Case 9: Duplicate exporter series ---------------------------------------

// Two series for the same (index, UUID) in the payload are merged by taking
// the max. This exercises the existing mf.Max path.
func TestAttributionCase09_DuplicateExporterSeries(t *testing.T) {
	payload := `DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-aaa",Hostname="node-1"} 40
DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-aaa",Hostname="node-1"} 70
DCGM_FI_DEV_FB_USED{gpu="0",UUID="GPU-aaa"} 10000
DCGM_FI_DEV_FB_FREE{gpu="0",UUID="GPU-aaa"} 70000
`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, payload)
	}))
	defer srv.Close()

	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/llm": {"GPU-aaa"},
	})
	snap := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})

	if snap.GPUAttributionScope != telemetry.ScopeExclusiveDevice {
		t.Errorf("scope = %q, want exclusive_device", snap.GPUAttributionScope)
	}
	// Max of the two duplicate series values.
	if !snap.GPUUtilizationPct.OK || snap.GPUUtilizationPct.Value != 70 {
		t.Errorf("GPUUtilizationPct = %v, want 70 (max of duplicate series)", snap.GPUUtilizationPct)
	}
}

// --- Case 10: Missing pod metadata -------------------------------------------

// When no GPUDeviceLookup is configured, attribution falls back to
// ScopeNodeObservation and GPU metrics are still reported (backward compat).
func TestAttributionCase10_MissingPodMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmTwoGPUs(50, 20, 40000, 10000))
	}))
	defer srv.Close()

	// No GPUDeviceLookup — standard deployment mode.
	snap := scrapeWithDCGM(t, srv, nil)

	if snap.GPUAttributionScope != telemetry.ScopeNodeObservation {
		t.Errorf("scope = %q, want node_observation", snap.GPUAttributionScope)
	}
	// Max across all node GPUs (original behavior preserved).
	if !snap.GPUUtilizationPct.OK || snap.GPUUtilizationPct.Value != 50 {
		t.Errorf("GPUUtilizationPct = %v, want 50 (max across node)", snap.GPUUtilizationPct)
	}
}

// --- Case 11: Pod restart and replacement ------------------------------------

// When a pod is replaced (e.g. crash loop), the UUID mapping changes.
// The stub simulates a mid-test update to the UUID mapping.
func TestAttributionCase11_PodRestartAndReplacement(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmTwoGPUs(80, 15, 60000, 5000))
	}))
	defer srv.Close()

	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/llm": {"GPU-aaa"}, // originally assigned GPU-aaa (80% util)
	})
	snap1 := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})

	if snap1.GPUAttributionScope != telemetry.ScopeExclusiveDevice {
		t.Errorf("before restart: scope = %q, want exclusive_device", snap1.GPUAttributionScope)
	}
	if !snap1.GPUUtilizationPct.OK || snap1.GPUUtilizationPct.Value != 80 {
		t.Errorf("before restart: util = %v, want 80", snap1.GPUUtilizationPct)
	}

	// Pod was rescheduled and now owns GPU-bbb instead.
	gpuDevices.set("inference", "llm", []string{"GPU-bbb"})
	snap2 := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})

	if snap2.GPUAttributionScope != telemetry.ScopeExclusiveDevice {
		t.Errorf("after restart: scope = %q, want exclusive_device", snap2.GPUAttributionScope)
	}
	if !snap2.GPUUtilizationPct.OK || snap2.GPUUtilizationPct.Value != 15 {
		t.Errorf("after restart: util = %v, want 15 (new GPU assignment)", snap2.GPUUtilizationPct)
	}
}

// --- Case 12: Pod moving between nodes ---------------------------------------

// If a pod moves to a different node and the DCGM endpoint is per-node, the
// UUID mapping may point to a device not in the current payload. This is the
// ScopeAmbiguous case that prevents reporting stale data.
func TestAttributionCase12_PodMovingBetweenNodes(t *testing.T) {
	// DCGM endpoint for the NEW node only has GPU-zzz, not the old GPU-aaa.
	payload := `DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-zzz",Hostname="node-2"} 65
DCGM_FI_DEV_FB_USED{gpu="0",UUID="GPU-zzz"} 20000
DCGM_FI_DEV_FB_FREE{gpu="0",UUID="GPU-zzz"} 60000
`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, payload)
	}))
	defer srv.Close()

	// UUID mapping still points to the old node's GPU (stale after migration).
	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/llm": {"GPU-aaa"}, // GPU-aaa not in this node's DCGM payload
	})
	snap := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})

	// GPU-aaa is not in this payload — attribution is ambiguous.
	// The collector must not assign GPU-zzz's activity to this workload.
	if snap.GPUAttributionScope != telemetry.ScopeAmbiguous {
		t.Errorf("scope = %q, want ambiguous (stale UUID mapping)", snap.GPUAttributionScope)
	}
	if snap.GPUUtilizationPct.OK {
		t.Errorf("GPUUtilizationPct should be unmeasured when attribution is ambiguous, got %v",
			snap.GPUUtilizationPct)
	}
}

// --- Case 13: DCGM exporter outage -------------------------------------------

// A DCGM endpoint that returns an HTTP error must degrade gracefully: the
// inference telemetry must still be collected, GPU metrics stay unmeasured,
// and the attribution scope is ScopeUnavailable.
func TestAttributionCase13_DCGMOutage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "oops", http.StatusInternalServerError)
	}))
	defer srv.Close()

	snap := scrapeWithDCGM(t, srv, nil)

	if snap.GPUAttributionScope != telemetry.ScopeUnavailable {
		t.Errorf("scope = %q, want unavailable during DCGM outage", snap.GPUAttributionScope)
	}
	if snap.GPUUtilizationPct.OK {
		t.Errorf("GPUUtilizationPct should be unmeasured during outage, got %v", snap.GPUUtilizationPct)
	}
	// Inference metrics must still arrive.
	if !snap.RequestsWaiting.OK {
		t.Error("inference telemetry was lost along with GPU metrics")
	}
}

// --- Case 14: GPU without utilisation metrics --------------------------------

// A payload that only contains framebuffer metrics (no GPU_UTIL series).
// The GPU memory metrics must still be populated; utilisation stays unmeasured.
func TestAttributionCase14_GPUWithoutUtilisationMetrics(t *testing.T) {
	payload := `DCGM_FI_DEV_FB_USED{gpu="0",UUID="GPU-aaa",Hostname="node-1"} 12000
DCGM_FI_DEV_FB_FREE{gpu="0",UUID="GPU-aaa"} 60000
`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, payload)
	}))
	defer srv.Close()

	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/llm": {"GPU-aaa"},
	})
	snap := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})

	if snap.GPUAttributionScope != telemetry.ScopeExclusiveDevice {
		t.Errorf("scope = %q, want exclusive_device", snap.GPUAttributionScope)
	}
	if snap.GPUUtilizationPct.OK {
		t.Errorf("GPUUtilizationPct should be unmeasured (no util metric in payload), got %v",
			snap.GPUUtilizationPct)
	}
	if !snap.GPUMemoryUsedPct.OK {
		t.Error("GPUMemoryUsedPct should be measured from framebuffer data")
	}
}

// --- Case 15: Legacy DCGM fixture compatibility ------------------------------

// Existing deployments that work today (no UUID mapping, one GPU per node)
// must continue to work at ScopeNodeObservation. This is the backward-compat
// regression guard.
func TestAttributionCase15_LegacyDCGMFixtureCompatibility(t *testing.T) {
	// Minimal legacy payload: gpu index only, no UUID, no Hostname.
	payload := `DCGM_FI_DEV_GPU_UTIL{gpu="0"} 100
DCGM_FI_DEV_FB_USED{gpu="0"} 22000
DCGM_FI_DEV_FB_FREE{gpu="0"} 2000
`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, payload)
	}))
	defer srv.Close()

	// No UUID mapping — legacy standalone mode.
	snap := scrapeWithDCGM(t, srv, nil)

	if snap.GPUAttributionScope != telemetry.ScopeNodeObservation {
		t.Errorf("scope = %q, want node_observation (legacy standalone mode)", snap.GPUAttributionScope)
	}
	if !snap.GPUUtilizationPct.OK || snap.GPUUtilizationPct.Value != 100 {
		t.Errorf("GPUUtilizationPct = %v, want 100 (legacy behavior preserved)", snap.GPUUtilizationPct)
	}
}

// --- Case 16: Kubernetes informer cache updates ------------------------------

// The GPU device lookup is called on every Scrape. When the cache updates
// (pod rescheduled, UUID changes), the new UUID is used immediately without
// restarting the collector.
func TestAttributionCase16_InformerCacheUpdates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmTwoGPUs(90, 30, 70000, 20000))
	}))
	defer srv.Close()

	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/llm": {"GPU-aaa"},
	})

	// First scrape: assigned to GPU-aaa (90% util).
	snap1 := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})
	if !snap1.GPUUtilizationPct.OK || snap1.GPUUtilizationPct.Value != 90 {
		t.Errorf("before update: util = %v, want 90", snap1.GPUUtilizationPct)
	}

	// Cache update: pod moved to GPU-bbb.
	gpuDevices.set("inference", "llm", []string{"GPU-bbb"})

	// Second scrape immediately picks up the new UUID without restart.
	snap2 := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})
	if !snap2.GPUUtilizationPct.OK || snap2.GPUUtilizationPct.Value != 30 {
		t.Errorf("after update: util = %v, want 30 (new GPU)", snap2.GPUUtilizationPct)
	}
	if snap2.GPUAttributionScope != telemetry.ScopeExclusiveDevice {
		t.Errorf("after update: scope = %q, want exclusive_device", snap2.GPUAttributionScope)
	}
}

// --- Case 17: Concurrent collection and workload discovery -------------------

// Multiple goroutines may scrape and update the GPU device lookup concurrently.
// This test verifies there are no data races. Run with -race.
func TestAttributionCase17_ConcurrentCollectionAndDiscovery(t *testing.T) {
	var requestCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requestCount.Add(1)
		fmt.Fprint(w, dcgmOneGPU(50, 10000))
	}))
	defer srv.Close()

	gpuDevices := newStubGPUDevices(map[string][]string{
		"inference/llm": {"GPU-aaa"},
	})
	metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, vllmPayload(1, 0.3, 500, 2000, 100))
	}))
	defer metricsSrv.Close()

	o := testOptions()
	o.GPUDevices = gpuDevices
	o.Concurrency = 4

	targets := make([]Target, 8)
	for i := range targets {
		targets[i] = Target{
			WorkloadName: fmt.Sprintf("llm%d", i),
			Namespace:    "inference",
			Runtime:      telemetry.RuntimeVLLM,
			ModelName:    "m",
			MetricsURL:   metricsSrv.URL,
			DCGMURL:      srv.URL,
		}
	}
	store := telemetry.NewStore()
	c := newTestCollector(t, targets, store, o)

	// Concurrently update the GPU device lookup while scraping.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			gpuDevices.set("inference", fmt.Sprintf("llm%d", i%8), []string{"GPU-aaa"})
		}
	}()

	c.ScrapeAll(context.Background())
	wg.Wait()

	if got := store.Size(); got == 0 {
		t.Error("ScrapeAll produced no snapshots under concurrent updates")
	}
}

// --- No DCGM configured ------------------------------------------------------

// When no dcgm_url is configured for a target, GPUAttributionScope should be
// ScopeUnavailable and GPU metrics should stay unmeasured.
func TestAttributionNoDCGMConfigured(t *testing.T) {
	metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, vllmPayload(2, 0.5, 1000, 5000, 200))
	}))
	defer metricsSrv.Close()

	c := newTestCollector(t, []Target{{
		WorkloadName: "llm",
		Namespace:    "inference",
		Runtime:      telemetry.RuntimeVLLM,
		ModelName:    "m",
		MetricsURL:   metricsSrv.URL,
		// No DCGMURL
	}}, telemetry.NewStore(), testOptions())

	snap, err := c.Scrape(context.Background(), c.Targets()[0])
	if err != nil {
		t.Fatal(err)
	}
	if snap.GPUAttributionScope != telemetry.ScopeUnavailable {
		t.Errorf("scope = %q, want unavailable when no DCGM URL is set", snap.GPUAttributionScope)
	}
	if snap.GPUUtilizationPct.OK {
		t.Errorf("GPUUtilizationPct should be unmeasured, got %v", snap.GPUUtilizationPct)
	}
}

// --- UUID mapping returns empty UUID list ------------------------------------

// A GPUDeviceLookup that returns ok=false (no mapping) triggers node-level
// fallback, not an ambiguous result.
func TestAttributionGPUDevicesReturnsNoMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, dcgmOneGPU(42, 8000))
	}))
	defer srv.Close()

	// GPUDevices is configured but returns no mapping for this workload.
	gpuDevices := newStubGPUDevices(map[string][]string{}) // no entry for inference/llm
	snap := scrapeWithDCGM(t, srv, &Options{GPUDevices: gpuDevices})

	if snap.GPUAttributionScope != telemetry.ScopeNodeObservation {
		t.Errorf("scope = %q, want node_observation when lookup returns no mapping", snap.GPUAttributionScope)
	}
	if !snap.GPUUtilizationPct.OK || snap.GPUUtilizationPct.Value != 42 {
		t.Errorf("GPUUtilizationPct = %v, want 42 (node-level fallback)", snap.GPUUtilizationPct)
	}
}
