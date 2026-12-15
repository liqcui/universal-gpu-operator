// Package metrics renders one unified metric set for a multi-vendor node.
//
// Metric names are the operator's own (accelerator_*), with optional aliases to
// DCGM field names so that existing NVIDIA dashboards can be reused for nodes
// whose vendor exposes equivalent signals. Rendering is done without
// prometheus/client_golang: a handful of gauges does not justify a dependency
// that doubles the scratch image size.
package metrics

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// Alias maps our canonical metric name to a DCGM field name.
//
// Only exact semantic *and unit* matches are aliased. Two rules follow from that:
//
//   - memory is NOT aliased. Our canonical metric is in bytes, DCGM's
//     DCGM_FI_DEV_FB_TOTAL/FB_USED are in MiB; pointing a dashboard panel at an
//     alias with a different unit is worse than having no alias at all.
//   - ECC is not aliased to XID. An uncorrected ECC count and an XID error count
//     are different events; the previous mapping made a clean-looking graph that
//     answered a different question.
var Alias = map[string]string{
	"accelerator_utilization_percent":   "DCGM_FI_DEV_GPU_UTIL",
	"accelerator_temperature_celsius":   "DCGM_FI_DEV_GPU_TEMP",
	"accelerator_ecc_uncorrected_total": "DCGM_FI_DEV_ECC_DBE_VOL_TOTAL",
}

// Snapshot is what /metrics exposes.
type Snapshot struct {
	Devices []vendors.Device
	Metrics []vendors.Metric
	// VendorReady carries one entry per *detected* vendor, ready or not, so a
	// vendor that recovers does not silently lose its series from the exposition
	// (a missing series looks identical to "this node never had that vendor").
	VendorReady map[vendors.ID]bool
	VendorError map[vendors.ID]string
	ScrapeError string
	UpdatedAt   time.Time
}

// Exporter serves the snapshot.
type Exporter struct {
	mu   sync.RWMutex
	snap Snapshot
}

// New returns an exporter with an empty snapshot.
func New() *Exporter { return &Exporter{snap: Snapshot{UpdatedAt: time.Now()}} }

// Set replaces the snapshot.
func (e *Exporter) Set(s Snapshot) {
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = time.Now()
	}
	e.mu.Lock()
	e.snap = s
	e.mu.Unlock()
}

// Handler returns the HTTP handler.
func (e *Exporter) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		e.mu.RLock()
		s := e.snap
		e.mu.RUnlock()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(render(s)))
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

func render(s Snapshot) string {
	var b strings.Builder

	up := 1.0
	if s.ScrapeError != "" {
		up = 0
	}
	header(&b, "accelerator_exporter_up", "1 when the last discovery produced a snapshot, 0 otherwise.")
	metric(&b, "accelerator_exporter_up", up)
	header(&b, "accelerator_devices_total", "Allocatable accelerators on this node, all vendors.")
	metric(&b, "accelerator_devices_total", float64(len(vendors.Allocatable(s.Devices))))

	header(&b, "accelerator_vendor_ready", "1 when the vendor's driver/runtime is ready on this node; labels: vendor, reason.")
	seenVendors := map[vendors.ID]bool{}
	keys := make([]string, 0, len(s.VendorReady)+len(s.VendorError))
	for k := range s.VendorReady {
		if !seenVendors[k] {
			seenVendors[k] = true
			keys = append(keys, string(k))
		}
	}
	for k := range s.VendorError {
		if !seenVendors[k] {
			seenVendors[k] = true
			keys = append(keys, string(k))
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		id := vendors.ID(k)
		v := 0.0
		if s.VendorReady[id] {
			v = 1
		}
		metric(&b, "accelerator_vendor_ready", v, "vendor", k, "reason", s.VendorError[id])
	}

	header(&b, "accelerator_device_health", "1 Healthy, 0.5 Degraded, 0 otherwise; labels: vendor, device, uuid, model, status.")
	for _, d := range s.Devices {
		val := 0.0
		switch d.Health {
		case vendors.HealthHealthy:
			val = 1
		case vendors.HealthDegraded:
			val = 0.5
		}
		metric(&b, "accelerator_device_health", val,
			"vendor", string(d.Vendor), "device", fmt.Sprintf("%d", d.Index),
			"uuid", d.UUID, "model", d.Model, "status", string(d.Health))
	}

	// Canonical metrics as reported by adapters, plus aliases.
	seen := map[string]bool{}
	for _, m := range s.Metrics {
		if !seen[m.Name] {
			header(&b, m.Name, defaultHelp(m))
			seen[m.Name] = true
		}
		metric(&b, m.Name, m.Value, pairs(m.Labels)...)
	}
	for _, m := range s.Metrics {
		alias, ok := Alias[m.Name]
		if !ok {
			continue
		}
		if !seen[alias] {
			header(&b, alias, "DCGM-compatible alias of "+m.Name)
			seen[alias] = true
		}
		metric(&b, alias, m.Value, pairs(m.Labels)...)
	}

	return b.String()
}

func defaultHelp(m vendors.Metric) string {
	if m.Help != "" {
		return m.Help
	}
	return "accelerator metric reported by the " + describe(m) + " adapter."
}

func describe(m vendors.Metric) string {
	if v, ok := m.Labels["vendor"]; ok {
		return v
	}
	return "vendor"
}

func pairs(l map[string]string) []string {
	if len(l) == 0 {
		return nil
	}
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		out = append(out, k, l[k])
	}
	return out
}

func header(b *strings.Builder, name, help string) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
}

func metric(b *strings.Builder, name string, value float64, labels ...string) {
	b.WriteString(name)
	if len(labels) > 0 {
		b.WriteString("{")
		for i := 0; i+1 < len(labels); i += 2 {
			if i > 0 {
				b.WriteString(",")
			}
			// The value is already escaped; %q would escape the backslashes a
			// second time and produce a label value that no longer matches what
			// the adapter reported.
			fmt.Fprintf(b, `%s="%s"`, labels[i], escape(labels[i+1]))
		}
		b.WriteString("}")
	}
	fmt.Fprintf(b, " %g\n", value)
}

func escape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}
