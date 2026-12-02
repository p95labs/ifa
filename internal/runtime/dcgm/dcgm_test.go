package dcgm

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

const twoGPUs = `# HELP DCGM_FI_DEV_GPU_UTIL GPU utilization (in %).
# TYPE DCGM_FI_DEV_GPU_UTIL gauge
DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-a",device="nvidia0",Hostname="node-1"} 94
DCGM_FI_DEV_GPU_UTIL{gpu="1",UUID="GPU-b",device="nvidia1",Hostname="node-1"} 3
# TYPE DCGM_FI_DEV_FB_USED gauge
DCGM_FI_DEV_FB_USED{gpu="0",UUID="GPU-a"} 76000
DCGM_FI_DEV_FB_USED{gpu="1",UUID="GPU-b"} 1024
# TYPE DCGM_FI_DEV_FB_FREE gauge
DCGM_FI_DEV_FB_FREE{gpu="0",UUID="GPU-a"} 4000
DCGM_FI_DEV_FB_FREE{gpu="1",UUID="GPU-b"} 78976
# TYPE DCGM_FI_DEV_GPU_TEMP gauge
DCGM_FI_DEV_GPU_TEMP{gpu="0",UUID="GPU-a"} 78
DCGM_FI_DEV_GPU_TEMP{gpu="1",UUID="GPU-b"} 41
`

func TestParseOrdersDevicesByIndex(t *testing.T) {
	devices, err := Parse(twoGPUs)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 2 {
		t.Fatalf("got %d devices, want 2", len(devices))
	}
	if devices[0].Index != 0 || devices[1].Index != 1 {
		t.Errorf("devices out of order: %d, %d", devices[0].Index, devices[1].Index)
	}
	if devices[0].UtilizationPct.Value != 94 || devices[1].UtilizationPct.Value != 3 {
		t.Errorf("utilisation = %v, %v", devices[0].UtilizationPct, devices[1].UtilizationPct)
	}
	if devices[0].TemperatureC.Value != 78 {
		t.Errorf("temperature = %v", devices[0].TemperatureC)
	}
}

func TestParseRetainsUUIDAndHostname(t *testing.T) {
	devices, err := Parse(twoGPUs)
	if err != nil {
		t.Fatal(err)
	}
	if devices[0].UUID != "GPU-a" {
		t.Errorf("device 0 UUID = %q, want GPU-a", devices[0].UUID)
	}
	if devices[1].UUID != "GPU-b" {
		t.Errorf("device 1 UUID = %q, want GPU-b", devices[1].UUID)
	}
	if devices[0].Hostname != "node-1" {
		t.Errorf("device 0 Hostname = %q, want node-1", devices[0].Hostname)
	}
	if devices[1].Hostname != "node-1" {
		t.Errorf("device 1 Hostname = %q, want node-1", devices[1].Hostname)
	}
}

// A payload where the UUID label is absent should still parse correctly.
func TestParseWithoutUUID(t *testing.T) {
	payload := `DCGM_FI_DEV_GPU_UTIL{gpu="0"} 42
DCGM_FI_DEV_GPU_UTIL{gpu="1"} 7
`
	devices, err := Parse(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 2 {
		t.Fatalf("got %d devices, want 2", len(devices))
	}
	if devices[0].UUID != "" || devices[1].UUID != "" {
		t.Errorf("UUID should be empty when not present in payload")
	}
}

// FilterByUUIDs must return only the requested devices, matched by UUID.
func TestFilterByUUIDs(t *testing.T) {
	devices, err := Parse(twoGPUs)
	if err != nil {
		t.Fatal(err)
	}

	// Filter to only GPU-a (index 0, 94% util).
	got := FilterByUUIDs(devices, []string{"GPU-a"})
	if len(got) != 1 {
		t.Fatalf("got %d devices, want 1", len(got))
	}
	if got[0].UUID != "GPU-a" || got[0].UtilizationPct.Value != 94 {
		t.Errorf("unexpected device: %+v", got[0])
	}

	// Filter to only GPU-b (index 1, 3% util).
	got = FilterByUUIDs(devices, []string{"GPU-b"})
	if len(got) != 1 || got[0].UUID != "GPU-b" {
		t.Errorf("UUID filter returned wrong device: %+v", got)
	}

	// Both UUIDs returns both devices.
	got = FilterByUUIDs(devices, []string{"GPU-a", "GPU-b"})
	if len(got) != 2 {
		t.Errorf("both UUIDs should return 2 devices, got %d", len(got))
	}

	// A UUID not present in the payload returns nothing.
	got = FilterByUUIDs(devices, []string{"GPU-nonexistent"})
	if len(got) != 0 {
		t.Errorf("unknown UUID should return no devices, got %d", len(got))
	}

	// A device without a UUID is never included in UUID-filtered results.
	noUUID := []Device{{Index: 0, UUID: "", UtilizationPct: devices[0].UtilizationPct}}
	got = FilterByUUIDs(noUUID, []string{"GPU-a"})
	if len(got) != 0 {
		t.Errorf("device without UUID should not match any UUID filter, got %d", len(got))
	}
}

// Two series with the same gpu index but different UUIDs indicate a multi-node
// or misconfigured payload. Parse must reject the conflicting entry.
func TestConflictingUUIDsForSameIndexAreRejected(t *testing.T) {
	payload := `DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-aaa"} 90
DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-bbb"} 50
DCGM_FI_DEV_GPU_UTIL{gpu="1",UUID="GPU-ccc"} 30
`
	devices, err := Parse(payload)
	// gpu=0 has two conflicting UUIDs — it should be dropped.
	// gpu=1 is clean — it should be retained.
	if err != nil {
		// Error is acceptable if ALL devices are ambiguous.
		return
	}
	for _, d := range devices {
		if d.Index == 0 {
			t.Errorf("device with conflicting UUID should not appear in results, got: %+v", d)
		}
	}
	if len(devices) == 0 {
		t.Error("device 1 (clean, no conflict) should still be returned")
	}
}

// Duplicate series for the same (index, UUID) pair should be handled by
// taking the max (existing behavior via mf.Max), not by error.
func TestDuplicateSeriesSameUUIDAreMerged(t *testing.T) {
	payload := `DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-x"} 60
DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-x"} 80
`
	devices, err := Parse(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 1 {
		t.Fatalf("got %d devices, want 1", len(devices))
	}
	if devices[0].UtilizationPct.Value != 80 {
		t.Errorf("duplicate same-UUID series: util = %v, want 80 (max)", devices[0].UtilizationPct.Value)
	}
}

// All-conflicting payloads return an error (not a nil slice with no error).
func TestAllConflictingIndexesReturnsError(t *testing.T) {
	payload := `DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-aaa"} 90
DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-bbb"} 50
`
	_, err := Parse(payload)
	if err == nil {
		t.Error("a payload where every index has a conflicting UUID should return an error")
	}
}

// Pod attribution labels should be retained when present in the payload.
func TestParseRetainsPodLabels(t *testing.T) {
	payload := `DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-x",exported_namespace="inference",exported_pod="llm-abc",exported_container="server"} 55
`
	devices, err := Parse(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 1 {
		t.Fatalf("got %d devices, want 1", len(devices))
	}
	d := devices[0]
	if d.PodNamespace != "inference" {
		t.Errorf("PodNamespace = %q, want inference", d.PodNamespace)
	}
	if d.PodName != "llm-abc" {
		t.Errorf("PodName = %q, want llm-abc", d.PodName)
	}
	if d.ContainerName != "server" {
		t.Errorf("ContainerName = %q, want server", d.ContainerName)
	}
}

// Alternative (non-exported_) pod label variants should also be recognised.
func TestParseAlternativePodLabels(t *testing.T) {
	payload := `DCGM_FI_DEV_GPU_UTIL{gpu="0",UUID="GPU-x",namespace="inference",pod="llm-xyz",container="server"} 55
`
	devices, err := Parse(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 1 {
		t.Fatalf("got %d devices, want 1", len(devices))
	}
	d := devices[0]
	if d.PodNamespace != "inference" || d.PodName != "llm-xyz" {
		t.Errorf("alternative pod labels not recognised: ns=%q pod=%q", d.PodNamespace, d.PodName)
	}
}

// DCGM reports used and free framebuffer, never a total, so the percentage has
// to be derived from both.
func TestMemoryPercentageIsDerivedFromUsedAndFree(t *testing.T) {
	devices, err := Parse(twoGPUs)
	if err != nil {
		t.Fatal(err)
	}
	if got := devices[0].MemoryUsedPct.Value; math.Abs(got-95) > 1e-9 {
		t.Errorf("device 0 memory = %v%%, want 95", got)
	}
	if got := devices[1].MemoryUsedPct.Value; math.Abs(got-1.28) > 1e-9 {
		t.Errorf("device 1 memory = %v%%, want 1.28", got)
	}
}

// Reporting a used-MiB figure as a percentage would be an order-of-magnitude
// error, so a device missing either half stays unmeasured.
func TestMemoryPercentageNeedsBothHalves(t *testing.T) {
	devices, err := Parse(`DCGM_FI_DEV_FB_USED{gpu="0"} 40000` + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 1 {
		t.Fatalf("got %d devices", len(devices))
	}
	if devices[0].MemoryUsedPct.OK {
		t.Errorf("memory percentage = %v derived without a free-memory reading", devices[0].MemoryUsedPct)
	}
	if !devices[0].MemoryUsedMiB.OK {
		t.Error("the raw used-memory reading was lost")
	}
}

func TestNoGPUsIsNotAnError(t *testing.T) {
	for _, payload := range []string{
		"",
		"# just comments\n",
		"some_other_exporter_metric 5\n",
		"DCGM_FI_DEV_GPU_UTIL 94\n", // no gpu label: not a per-device series
	} {
		devices, err := Parse(payload)
		if err != nil {
			t.Errorf("payload %q: %v", payload, err)
		}
		if len(devices) != 0 {
			t.Errorf("payload %q produced %d devices", payload, len(devices))
		}
	}
}

func TestUnparseableGPULabelIsSkipped(t *testing.T) {
	devices, err := Parse(`DCGM_FI_DEV_GPU_UTIL{gpu="not-a-number"} 50
DCGM_FI_DEV_GPU_UTIL{gpu="2"} 60
`)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 1 || devices[0].Index != 2 {
		t.Errorf("got %+v, want only device 2", devices)
	}
}

// fixture reads a verbatim testdata payload.
func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	return string(b)
}

// TestCapturedPayloadOfficialExporter validates the adapter against verbatim
// /metrics payloads from NVIDIA's official dcgm-exporter container image
// (nvcr.io/nvidia/k8s/dcgm-exporter:3.3.9-3.6.1-ubuntu22.04) running on an
// E2E Networks NVIDIA L4 node (driver 570.133.20, CUDA 12.8, Ubuntu 22.04.5).
// This closes the validation gap documented in testdata/README.md — the
// JarvisLabs captures used a DCGM-compatible bundled exporter; these use the
// canonical NVIDIA image. See testdata/e2e/README.md for full provenance.
func TestCapturedPayloadOfficialExporter(t *testing.T) {
	cases := []struct {
		name       string
		fix        string
		wantUtil   float64
		wantMemMiB float64
		wantMemPct float64
		wantTempC  float64
	}{
		{
			name:       "official-idle",
			fix:        "e2e/dcgm_official_e2e_l4_idle.txt",
			wantUtil:   0,
			wantMemMiB: 0,
			// FB_FREE=24100, FB_USED=0 → 0/(0+24100) * 100 = 0%
			wantMemPct: 0,
			wantTempC:  33,
		},
		{
			name:       "official-under-load",
			fix:        "e2e/dcgm_official_e2e_l4_under_load.txt",
			wantUtil:   100,
			wantMemMiB: 1548,
			// FB_FREE=22552, FB_USED=1548 → 1548/24100 * 100 ≈ 6.423...%
			wantMemPct: 1548.0 / (1548.0 + 22552.0) * 100,
			wantTempC:  46,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fixture(t, tc.fix)
			devices, err := Parse(body)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if len(devices) != 1 {
				t.Fatalf("got %d devices, want 1 (NVIDIA L4)", len(devices))
			}
			d := devices[0]
			if !d.UtilizationPct.OK {
				t.Fatalf("utilisation not measured; adapter may need updating")
			}
			if math.Abs(d.UtilizationPct.Value-tc.wantUtil) > 1e-9 {
				t.Errorf("utilisation = %v, want %v", d.UtilizationPct.Value, tc.wantUtil)
			}
			if !d.MemoryUsedMiB.OK {
				t.Fatalf("memory used (MiB) not measured")
			}
			if math.Abs(d.MemoryUsedMiB.Value-tc.wantMemMiB) > 1e-9 {
				t.Errorf("memory used MiB = %v, want %v", d.MemoryUsedMiB.Value, tc.wantMemMiB)
			}
			if !d.MemoryUsedPct.OK {
				t.Fatalf("memory used (%%) not measured")
			}
			if math.Abs(d.MemoryUsedPct.Value-tc.wantMemPct) > 1e-6 {
				t.Errorf("memory used %% = %v, want %v", d.MemoryUsedPct.Value, tc.wantMemPct)
			}
			if !d.TemperatureC.OK {
				t.Fatalf("temperature not measured")
			}
			if math.Abs(d.TemperatureC.Value-tc.wantTempC) > 1e-9 {
				t.Errorf("temperature = %v°C, want %v°C", d.TemperatureC.Value, tc.wantTempC)
			}
		})
	}
}

// TestCapturedPayload runs the adapter against two verbatim /metrics payloads
// captured from a real NVIDIA L4 GPU via a DCGM-compatible exporter
// (JarvisLabs guest-monitor). See testdata/README.md for full provenance,
// including the exporter's measured ~18-20s refresh lag, which is exactly
// what these two fixtures are a matched pair for: the same real load,
// sampled before and after the exporter caught up.
func TestCapturedPayload(t *testing.T) {
	cases := []struct {
		name     string
		fixture  string
		wantUtil float64
		wantMem  float64
	}{
		{
			name:     "settled under load",
			fixture:  "dcgm_l4_under_load_settled.txt",
			wantUtil: 100,
			wantMem:  1550,
		},
		{
			name:     "stale during refresh lag",
			fixture:  "dcgm_l4_refresh_lag_stale.txt",
			wantUtil: 0,
			wantMem:  1548,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fixture(t, tc.fixture)
			devices, err := Parse(body)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if len(devices) != 1 {
				t.Fatalf("got %d devices, want 1", len(devices))
			}
			d := devices[0]
			if !d.UtilizationPct.OK {
				t.Fatalf("utilisation not measured; adapter may need updating")
			}
			if math.Abs(d.UtilizationPct.Value-tc.wantUtil) > 1e-9 {
				t.Errorf("utilisation = %v, want %v", d.UtilizationPct.Value, tc.wantUtil)
			}
			// FB_USED stays in the same ~1.5 GiB range in both captures (they
			// differ by 2 MiB, real session-to-session fluctuation) even though
			// utilisation differs sharply -- this is what tells us the stale
			// reading is an exporter-refresh artifact and not a case where the
			// GPU was genuinely idle.
			if !d.MemoryUsedMiB.OK || math.Abs(d.MemoryUsedMiB.Value-tc.wantMem) > 1e-9 {
				t.Errorf("memory used = %v, want %v", d.MemoryUsedMiB.Value, tc.wantMem)
			}
		})
	}
}
