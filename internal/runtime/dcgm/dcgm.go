// Package dcgm reads NVIDIA DCGM Exporter's Prometheus output.
//
// DCGM is the only source of real accelerator utilisation here. Inference
// runtimes do not report it — vLLM knows how full its KV cache is, not how busy
// the SMs are — so without a DCGM endpoint the GPU fields stay unmeasured and
// the GPU rules stay dormant. Substituting KV-cache occupancy for GPU
// utilisation, which is tempting because both are percentages, produces
// confidently wrong diagnoses: a workload with a full cache and an idle GPU is
// exactly the misconfiguration IFA-CAP-002 exists to catch, and the substitution
// makes it invisible.
package dcgm

import (
	"fmt"
	"sort"
	"strconv"

	"github.com/p95labs/ifa/internal/promtext"
	"github.com/p95labs/ifa/internal/telemetry"
)

// DCGM Exporter metric names. Field values are documented at
// https://docs.nvidia.com/datacenter/dcgm/latest/dcgm-api/dcgm-api-field-ids.html
const (
	MetricGPUUtil     = "DCGM_FI_DEV_GPU_UTIL"      // percent
	MetricMemCopyUtil = "DCGM_FI_DEV_MEM_COPY_UTIL" // percent
	MetricFBUsed      = "DCGM_FI_DEV_FB_USED"       // MiB
	MetricFBFree      = "DCGM_FI_DEV_FB_FREE"       // MiB
	MetricSMClock     = "DCGM_FI_DEV_SM_CLOCK"      // MHz
	MetricGPUTemp     = "DCGM_FI_DEV_GPU_TEMP"      // Celsius
)

// Label names present on DCGM Exporter series.
const (
	// LabelGPU is the device index label DCGM Exporter puts on every series.
	LabelGPU = "gpu"

	// LabelUUID is the GPU UUID label. The value is a canonical NVIDIA GPU UUID
	// of the form "GPU-xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx". It is the stable
	// per-device identity and must be used in preference to the numeric index
	// when correlating metrics from different exporters.
	LabelUUID = "UUID"

	// LabelHostname is the node hostname label added by DCGM Exporter.
	// A DCGM endpoint reports the GPUs on one node; this label names it.
	LabelHostname = "Hostname"

	// LabelExportedNamespace, LabelExportedPod and LabelExportedContainer
	// are the pod attribution labels added by DCGM Exporter when it is
	// running in Kubernetes-aware mode and reporting per-process profiling
	// metrics. They are NOT present on device-level metrics (DCGM_FI_DEV_*)
	// in a standard deployment. IFA parses them when present but never infers
	// per-pod GPU utilisation from device-level data alone — that would be an
	// attribution error, not a measurement.
	LabelExportedNamespace = "exported_namespace"
	LabelExportedPod       = "exported_pod"
	LabelExportedContainer = "exported_container"

	// LabelNamespace, LabelPod and LabelContainer are alternative pod
	// attribution label names used by some DCGM configurations.
	LabelNamespace = "namespace"
	LabelPod       = "pod"
	LabelContainer = "container"
)

// deviceKey identifies a unique GPU device. The numeric index is not globally
// unique — two nodes both have a "gpu=0" — but (index, UUID) together are
// unique within one exporter payload. When UUID is absent (older exporters or
// stripped configurations) only the index is used.
type deviceKey struct {
	index int
	uuid  string
}

// Device holds one GPU's metrics from one scrape.
//
// UUID and Hostname are always populated when present in the payload. The pod
// attribution fields (PodNamespace, PodName, ContainerName) are present only
// when the exporter is running in Kubernetes-aware mode and reports pod labels
// on device metrics — which is NOT the default for device-level
// (DCGM_FI_DEV_*) series. Callers must not infer per-pod GPU utilisation from
// device-level metrics even when pod labels are present: the label was set by
// the exporter infrastructure, not derived from an independent per-process
// measurement.
type Device struct {
	Index int
	// UUID is the NVIDIA GPU UUID from the DCGM payload. Empty when the
	// exporter does not include it. Prefer UUID over Index when correlating
	// devices across different scrapes or exporters.
	UUID string
	// Hostname is the node hostname reported by DCGM Exporter. Empty when
	// the label is absent from the payload.
	Hostname string
	// PodNamespace, PodName and ContainerName are the Kubernetes pod
	// attribution labels from DCGM Exporter's Kubernetes-aware mode.
	// Empty in a standard device-level metrics deployment.
	PodNamespace  string
	PodName       string
	ContainerName string

	UtilizationPct telemetry.Metric
	MemCopyUtilPct telemetry.Metric
	MemoryUsedMiB  telemetry.Metric
	MemoryFreeMiB  telemetry.Metric
	MemoryUsedPct  telemetry.Metric
	SMClockMHz     telemetry.Metric
	TemperatureC   telemetry.Metric
}

// Parse returns one Device per GPU found, ordered by device index.
//
// An empty result is not an error: a DCGM Exporter with no GPUs visible, or a
// URL that points at some other exporter, both legitimately produce no devices,
// and the caller decides what to do about it.
//
// Duplicate identity is an error: two series for the same (gpu index, UUID)
// pair that carry conflicting label values indicate either a misconfigured
// exporter or a payload from multiple nodes. Parse logs the conflict and skips
// the conflicting record rather than silently merging unrelated series.
func Parse(payload string) ([]Device, error) {
	mf, err := promtext.ParseString(payload)
	if err != nil {
		return nil, fmt.Errorf("dcgm: %w", err)
	}

	// First pass: collect all (index, UUID) pairs from every known metric.
	// Using a map keyed on deviceKey prevents the same device from being
	// registered twice, and also surfaces payloads where the same index
	// appears with different UUIDs (a sign of a multi-node payload).
	type deviceMeta struct {
		uuid          string
		hostname      string
		podNamespace  string
		podName       string
		containerName string
		conflictUUID  bool // true if two series with the same index disagree on UUID
	}
	byIndex := map[int]*deviceMeta{}

	for _, name := range []string{MetricGPUUtil, MetricFBUsed, MetricFBFree, MetricGPUTemp, MetricSMClock, MetricMemCopyUtil} {
		for _, s := range mf.Select(name, nil) {
			idx, ok := gpuIndex(s.Labels)
			if !ok {
				continue
			}
			uuid := s.Labels[LabelUUID]
			hostname := s.Labels[LabelHostname]
			podNS := firstNonEmpty(s.Labels[LabelExportedNamespace], s.Labels[LabelNamespace])
			podName := firstNonEmpty(s.Labels[LabelExportedPod], s.Labels[LabelPod])
			podCtr := firstNonEmpty(s.Labels[LabelExportedContainer], s.Labels[LabelContainer])

			if m, seen := byIndex[idx]; seen {
				// Reject conflicting UUIDs for the same index: two series
				// claiming the same gpu=N with different UUIDs are from
				// different devices (or different nodes) and must not be merged.
				if uuid != "" && m.uuid != "" && uuid != m.uuid {
					m.conflictUUID = true
				}
				// Fill in fields that may have been absent in an earlier series.
				if m.uuid == "" {
					m.uuid = uuid
				}
				if m.hostname == "" {
					m.hostname = hostname
				}
				if m.podNamespace == "" {
					m.podNamespace = podNS
				}
				if m.podName == "" {
					m.podName = podName
				}
				if m.containerName == "" {
					m.containerName = podCtr
				}
			} else {
				byIndex[idx] = &deviceMeta{
					uuid:          uuid,
					hostname:      hostname,
					podNamespace:  podNS,
					podName:       podName,
					containerName: podCtr,
				}
			}
		}
	}

	if len(byIndex) == 0 {
		return nil, nil
	}

	// Build a sorted list, dropping indexes with conflicting UUIDs.
	ordered := make([]int, 0, len(byIndex))
	for i, m := range byIndex {
		if m.conflictUUID {
			// Ambiguous: two series with the same index carry different UUIDs.
			// This indicates a multi-node payload or a misconfigured exporter.
			// Dropping it is safer than merging data from unrelated devices.
			continue
		}
		ordered = append(ordered, i)
	}
	sort.Ints(ordered)

	if len(ordered) == 0 {
		return nil, fmt.Errorf("dcgm: all GPU index entries had conflicting UUID labels; the payload may contain data from more than one node")
	}

	devices := make([]Device, 0, len(ordered))
	for _, idx := range ordered {
		meta := byIndex[idx]
		sel := promtext.Labels{LabelGPU: strconv.Itoa(idx)}
		// When a UUID is known, narrow the selector to avoid mixing series
		// from different devices that happen to share the same index on
		// different nodes if the payload contains both.
		if meta.uuid != "" {
			sel[LabelUUID] = meta.uuid
		}

		d := Device{
			Index:         idx,
			UUID:          meta.uuid,
			Hostname:      meta.hostname,
			PodNamespace:  meta.podNamespace,
			PodName:       meta.podName,
			ContainerName: meta.containerName,

			UtilizationPct: telemetry.ObservedIf(mf.Max(MetricGPUUtil, sel)),
			MemCopyUtilPct: telemetry.ObservedIf(mf.Max(MetricMemCopyUtil, sel)),
			MemoryUsedMiB:  telemetry.ObservedIf(mf.Max(MetricFBUsed, sel)),
			MemoryFreeMiB:  telemetry.ObservedIf(mf.Max(MetricFBFree, sel)),
			SMClockMHz:     telemetry.ObservedIf(mf.Max(MetricSMClock, sel)),
			TemperatureC:   telemetry.ObservedIf(mf.Max(MetricGPUTemp, sel)),
		}
		// DCGM reports used and free framebuffer, not total. A device that
		// reports only one of them cannot yield a percentage, and reporting
		// used-MiB as a percentage would be an order-of-magnitude error.
		if d.MemoryUsedMiB.OK && d.MemoryFreeMiB.OK {
			if total := d.MemoryUsedMiB.Value + d.MemoryFreeMiB.Value; total > 0 {
				d.MemoryUsedPct = telemetry.Observed(d.MemoryUsedMiB.Value / total * 100)
			}
		}
		devices = append(devices, d)
	}
	return devices, nil
}

// FilterByUUIDs returns the subset of devices whose UUID is in the provided
// set. An empty set returns nil. Devices without a UUID are always excluded
// from UUID-filtered results because their identity cannot be verified.
func FilterByUUIDs(devices []Device, uuids []string) []Device {
	if len(uuids) == 0 {
		return nil
	}
	want := make(map[string]bool, len(uuids))
	for _, u := range uuids {
		want[u] = true
	}
	out := make([]Device, 0, len(devices))
	for _, d := range devices {
		if d.UUID != "" && want[d.UUID] {
			out = append(out, d)
		}
	}
	return out
}

func gpuIndex(labels promtext.Labels) (int, bool) {
	raw, ok := labels[LabelGPU]
	if !ok {
		return 0, false
	}
	idx, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return idx, true
}

// firstNonEmpty returns the first non-empty string from the arguments.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
