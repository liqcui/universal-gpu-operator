// Package metax adapts MetaX (沐曦) GPUs.
//
// Hardware facts confirmed on cluster-c (2026-12-23, MetaX C550, driver 3.100.2):
//
//   - PCI vendor 0x9999, device 0x4000, class 0x0380 (display/other). The vendor
//     ID that earlier revisions carried as an unverified placeholder is the real
//     one; it is only ever matched together with class 03 so a non-display
//     device from the same vendor cannot be claimed.
//   - Every card is driven by the `metax` module and exposes /dev/mxcd plus a
//     DRM pair. The card numbering is NOT the enumeration index: an ASPEED BMC
//     owns card0 and the eight GPUs are card1..card8, so the mapping is read from
//     /sys/bus/pci/devices/<bdf>/drm exactly like AMD and Intel.
//   - The kernel driver restricts the per-card `smi/` sysfs attributes and
//     mx-smi's device queries to privileged containers (unprivileged reads fail
//     with EPERM / "MetaX Sysfs File Unaccessible"). Allocation still works
//     without those reads; labels and metrics need privileged=true on the
//     agent/labeler components, the same trade-off PPU made for ppu-smi.
//   - The host mx-smi binary lives at /opt/mxdriver/bin/mx-smi (symlinked from
//     /usr/bin/mx-smi). It is executed from the hostPath mount, never baked into
//     the image. Without it the adapter still enumerates via sysfs and falls
//     back to the BDF as the device UUID.
package metax

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/driver"
	"github.com/liqcui/universal-gpu-operator/pkg/runtime"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// pciVendorID is MetaX's PCI vendor ID, verified on cluster-c with
// `lspci -nn -d ::03xx` ("Device [9999:4000]").
const pciVendorID = "9999"

// nativeResource is the resource name this card is advertised under in native mode.
const nativeResource = "metax-tech.com/gpu"

// mxSmiName is the host CLI used for UUID discovery and telemetry.
const mxSmiName = "mx-smi"

// candidateSMIPaths are searched when the agent's --sdk-path hint points at a
// different vendor's tool (the operator passes the PPU path on every node).
var candidateSMIPaths = []string{
	"/opt/mxdriver/bin/mx-smi",
	"/usr/local/bin/mx-smi",
	"/usr/bin/mx-smi",
}

// bdfPattern matches the 4-digit-domain BDFs mx-smi prints and sysfs uses.
var bdfPattern = regexp.MustCompile(`(?i)^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-9]$`)

// smiListPattern parses one line of `mx-smi -L`:
//
//	GPU#0    MXC550      0000:23:00.0   Available (UUID: GPU-...)
var smiListPattern = regexp.MustCompile(`(?i)^GPU#\d+\s+(\S+)\s+([0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-9])\s+(.*)$`)

// Adapter implements vendors.Vendor.
type Adapter struct{}

// New returns the adapter.
func New() *Adapter { return &Adapter{} }

func init() { vendors.Register(New()) }

// ID implements vendors.Vendor.
func (a *Adapter) ID() vendors.ID { return vendors.MetaX }

// DisplayName implements vendors.Vendor.
func (a *Adapter) DisplayName() string { return "MetaX GPU" }

// Match implements vendors.Vendor.
func (a *Adapter) Match(d discovery.PCIDevice) bool {
	return d.VendorID == pciVendorID && discovery.MatchClassPrefix(d.Class, "03")
}

// Capabilities implements vendors.Vendor.
//
// Slicing is false: the vendor SDK supports it (sgpu), this build does not.
// Claiming otherwise would make every slice request appear valid until Allocate.
func (a *Adapter) Capabilities() vendors.Capabilities {
	return vendors.Capabilities{
		NeedsRuntimeHook: false, // device nodes + MACA env; the node's metax runtime supplies /opt/maca
		CDI:              false,
		MIG:              false,
		Slicing:          false,
		Metrics:          true, // mx-smi JSON + per-card sysfs smi attributes
		Topology:         true, // NUMA node from PCI sysfs
		SharedControl:    true, // /dev/mxcd is shared by every card
	}
}

// Driver implements vendors.Vendor.
func (a *Adapter) Driver() vendors.DriverProvider {
	return driver.Inspector{
		Modules:       []string{"metax"},
		VersionModule: "metax",
	}
}

// Runtime implements vendors.Vendor.
func (a *Adapter) Runtime() vendors.RuntimeProvider { return runtime.None{} }

// smiListEntry is the subset of `mx-smi -L` the adapter uses.
type smiListEntry struct {
	uuid  string
	model string
}

// smiGPU is the subset of `mx-smi -j` for one GPU. Optional fields are kept as
// json.RawMessage so a string ("45.250") and a number (45.25) both parse.
type smiGPU struct {
	UnavailableReason string                     `json:"unavailable_reason"`
	Hotspot           json.RawMessage            `json:"hotspot"`
	Utilization       json.RawMessage            `json:"utilization"`
	Clocks            map[string]json.RawMessage `json:"clocks"`
	BoardPower        struct {
		Power map[string]json.RawMessage `json:"power"`
	} `json:"board_power"`
	RasCount map[string]json.RawMessage `json:"ras_count"`
}

// Enumerate implements vendors.Vendor.
func (a *Adapter) Enumerate(ctx context.Context, in vendors.EnumerateInput) ([]vendors.Device, error) {
	matched := make([]discovery.PCIDevice, 0, 8)
	for _, p := range in.Discovery.PCI {
		if a.Match(p) {
			matched = append(matched, p)
		}
	}
	if len(matched) == 0 {
		return nil, nil
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].BDF < matched[j].BDF })

	mxcd := filepath.Join(in.DevRoot, "mxcd")
	if !discovery.Exists(mxcd) {
		return nil, fmt.Errorf("%w: /dev/mxcd is missing", vendors.ErrNotReady)
	}

	driverVersion, _ := discovery.ReadFileTrim(filepath.Join(in.SysRoot, "module", "metax", "version"))
	smiPath := resolveSMIPath(in.SMIPath)
	list := querySMIList(ctx, smiPath)
	gpus := querySMIJSON(ctx, smiPath)

	devices := make([]vendors.Device, 0, len(matched))
	for i, p := range matched {
		pciDir := filepath.Join(in.SysRoot, "bus", "pci", "devices", p.BDF)
		d := vendors.Device{
			Vendor:         vendors.MetaX,
			NativeResource: nativeResource,
			BDF:            p.BDF,
			Index:          i,
			NUMA:           p.NUMANode,
			Health:         vendors.HealthHealthy,
			Capabilities:   a.Capabilities(),
			// Same environment the official device plugin injects; MACA_PATH
			// points at the user-space SDK the node's metax runtime mounts.
			Envs: map[string]string{
				"MACA_PATH":       "/opt/maca",
				"MACA_CLANG_PATH": "/opt/maca/mxgpu_llvm/bin",
			},
		}

		entry := list[strings.ToLower(p.BDF)]
		d.Model = entry.model
		if d.Model == "" {
			d.Model = readShowCardName(pciDir)
		}
		if d.Model == "" {
			d.Model = "MetaX-" + strings.ToLower(p.DeviceID)
		}
		if entry.uuid != "" {
			d.UUID = entry.uuid
		} else {
			// Stable for the life of the node; matches the old fallback and keeps
			// allocation working when the SMI binary is unavailable/unprivileged.
			d.UUID = p.BDF
		}

		// The only reliable card -> DRM mapping. card0 is the BMC on cluster-c.
		card, render, drmErr := discovery.DRMNodeNames(in.SysRoot, p.BDF)
		d.DevNodes = []string{mxcd}
		if drmErr != nil || card == "" || render == "" {
			d.Health = vendors.HealthUnknown
			d.Reason = "no DRM nodes (is this card bound to metax?)"
		} else {
			d.DevNodes = append(d.DevNodes,
				filepath.Join(in.DevRoot, "dri", card),
				filepath.Join(in.DevRoot, "dri", render),
			)
		}

		if mib, ok := readMemoryMiB(pciDir, "mem_vram_total", "showmeminfo"); ok {
			d.MemoryMiB = mib
		}

		// Facts for the official-compatible metax-tech.com/gpu.* label family.
		facts := map[string]string{}
		if d.Model != "" {
			facts["product"] = d.Model
			if fam := familyForModel(d.Model); fam != "" {
				facts["family"] = fam
			}
		}
		if d.MemoryMiB > 0 {
			facts["memory"] = fmt.Sprintf("%dGB", (d.MemoryMiB+1023)/1024)
		}
		if driverVersion != "" {
			facts["driver-version"] = driverVersion
		}
		if len(facts) > 0 {
			d.Labels = facts
		}

		var gpu *smiGPU
		if g, ok := gpus[strings.ToLower(p.BDF)]; ok {
			gp := g
			gpu = &gp
		}
		if u, ok := buildUsage(pciDir, gpu); ok {
			d.Usage = u
		}

		// The JSON query reports the hardware state; mx-smi -L only reports the
		// sysfs permission failure when the agent is unprivileged, which is a
		// deployment choice and must not remove capacity.
		if gpu != nil && gpu.UnavailableReason != "" {
			d.Health = vendors.HealthUnhealthy
			d.Reason = "unavailable: " + gpu.UnavailableReason
		}
		if d.Health == vendors.HealthHealthy && d.Usage != nil && d.Usage.ECCErrors > 0 {
			d.Health = vendors.HealthUnhealthy
			d.Reason = fmt.Sprintf("uncorrected ECC errors=%d", d.Usage.ECCErrors)
		}
		for _, n := range d.DevNodes {
			if !discovery.Exists(n) {
				d.Health = vendors.HealthUnknown
				d.Reason = "device node absent: " + n
				break
			}
		}

		devices = append(devices, d)
	}
	return devices, nil
}

// resolveSMIPath prefers the caller's path when it really is mx-smi, then the
// sibling of the configured SDK path, then well-known host locations.
func resolveSMIPath(hint string) string {
	if hint != "" {
		if filepath.Base(hint) == mxSmiName && discovery.Exists(hint) {
			return hint
		}
		sibling := filepath.Join(filepath.Dir(hint), mxSmiName)
		if discovery.Exists(sibling) {
			return sibling
		}
	}
	for _, p := range candidateSMIPaths {
		if discovery.Exists(p) {
			return p
		}
	}
	return ""
}

func querySMIList(ctx context.Context, smiPath string) map[string]smiListEntry {
	if smiPath == "" {
		return nil
	}
	text, _ := runSMI(ctx, smiPath, "-L")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return parseSMIList(text)
}

func querySMIJSON(ctx context.Context, smiPath string) map[string]smiGPU {
	if smiPath == "" {
		return nil
	}
	// mx-smi -j exits non-zero on driver 3.100.2 (observed exit 26 on
	// cluster-c) even though it prints the complete JSON document. Gating on the
	// exit status silently dropped utilization, power and ECC metrics.
	text, _ := runSMI(ctx, smiPath, "-j")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return parseSMIJSON(text)
}

func runSMI(ctx context.Context, smiPath string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Output() preserves stdout on a non-zero exit, which is what makes
	// querySMIJSON work against mx-smi's non-zero JSON exit.
	out, err := exec.CommandContext(ctx, smiPath, args...).Output()
	if err != nil {
		return string(out), fmt.Errorf("run %s %v: %w", smiPath, args, err)
	}
	return string(out), nil
}

func parseSMIList(text string) map[string]smiListEntry {
	out := map[string]smiListEntry{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToUpper(line), "GPU#") {
			continue
		}
		m := smiListPattern.FindStringSubmatch(line)
		if len(m) != 4 {
			continue
		}
		entry := smiListEntry{
			model: strings.TrimSpace(m[1]),
			uuid:  extractUUID(m[3]),
		}
		out[strings.ToLower(m[2])] = entry
	}
	return out
}

func extractUUID(tail string) string {
	i := strings.Index(strings.ToUpper(tail), "UUID:")
	if i < 0 {
		return ""
	}
	s := strings.TrimSpace(tail[i+len("UUID:"):])
	if j := strings.IndexAny(s, ")\t ;"); j >= 0 {
		s = s[:j]
	}
	return strings.TrimSpace(s)
}

func parseSMIJSON(text string) map[string]smiGPU {
	i := strings.Index(text, "{")
	if i < 0 {
		return nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text[i:]), &top); err != nil {
		return nil
	}
	out := map[string]smiGPU{}
	for k, raw := range top {
		if !bdfPattern.MatchString(k) {
			continue
		}
		var g smiGPU
		if err := json.Unmarshal(raw, &g); err != nil {
			continue
		}
		out[strings.ToLower(k)] = g
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildUsage(pciDir string, gpu *smiGPU) (*vendors.Usage, bool) {
	u := &vendors.Usage{
		MemoryUsedMiB:       -1,
		UtilizationPct:      -1,
		TemperatureC:        -1,
		JunctionTempC:       -1,
		MemoryTempC:         -1,
		ECCErrors:           -1,
		PowerWatts:          -1,
		SMClockMHz:          -1,
		MemoryClockMHz:      -1,
		MemoryCopyUtilPct:   -1,
		PCIeLinkWidth:       -1,
		PCIeLinkGen:         -1,
		RetiredPagesPending: -1,
		XIDErrors:           -1,
	}
	have := false

	// mem_vram_* sit directly in the PCI device directory and are readable even
	// without the SMI privilege; the driver reports KiB.
	if used, ok := readMemoryMiB(pciDir, "mem_vram_used", "showmemuse"); ok {
		u.MemoryUsedMiB = used
		have = true
	}

	if gpu != nil {
		if v, ok := parseFlexFloat(gpu.Utilization); ok {
			u.UtilizationPct = int(v)
			have = true
		}
		if v, ok := parseFlexFloat(gpu.Hotspot); ok {
			u.TemperatureC = int(math.Round(v))
			have = true
		}
		if v, ok := parseFlexFloat(gpu.Clocks["XCORE"]); ok && v > 0 {
			u.SMClockMHz = int(v)
			have = true
		}
		if v, ok := parseFlexFloat(gpu.Clocks["MC"]); ok && v > 0 {
			u.MemoryClockMHz = int(v)
			have = true
		}
		if v, ok := sumJSONFloats(gpu.BoardPower.Power); ok {
			u.PowerWatts = v
			have = true
		}
		if v, ok := sumUncorrectedECC(gpu.RasCount); ok {
			u.ECCErrors = v
			have = true
		}
	}

	// Per-card sysfs fallbacks. They also work when the JSON query degrades.
	if u.TemperatureC < 0 {
		if v, ok := readShowTemp(pciDir); ok {
			u.TemperatureC = v
			have = true
		}
	}
	if u.SMClockMHz <= 0 {
		if v, ok := readShowClock(pciDir, "xcore clock"); ok {
			u.SMClockMHz = v
			have = true
		}
	}
	if u.MemoryClockMHz <= 0 {
		if v, ok := readShowClock(pciDir, "mc0 clock"); ok {
			u.MemoryClockMHz = v
			have = true
		}
	}
	if w, ok := readSMIStringInt(pciDir, "pcicurrentlinkwidth"); ok {
		u.PCIeLinkWidth = w
		have = true
	}
	if speed, ok := readSMIStringFloat(pciDir, "pcicurrentlinkspeed"); ok {
		if gen := pcieGenFromSpeed(speed); gen > 0 {
			u.PCIeLinkGen = gen
			have = true
		}
	}

	if !have {
		return nil, false
	}
	return u, true
}

func parseFlexFloat(raw json.RawMessage) (float64, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0, false
	}
	if s[0] == '"' {
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return 0, false
		}
		s = strings.TrimSpace(str)
	}
	s = strings.Trim(strings.TrimSpace(s), "[]")
	if s == "" || strings.EqualFold(s, "N/A") {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func sumJSONFloats(m map[string]json.RawMessage) (float64, bool) {
	if len(m) == 0 {
		return 0, false
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	total, n := 0.0, 0
	for _, k := range keys {
		if v, ok := parseFlexFloat(m[k]); ok {
			total += v
			n++
		}
	}
	if n == 0 {
		return 0, false
	}
	return total, true
}

func sumUncorrectedECC(ras map[string]json.RawMessage) (int, bool) {
	if len(ras) == 0 {
		return 0, false
	}
	raw, ok := ras["uncorrected_error"]
	if !ok {
		return 0, false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return 0, false
	}
	total, n := 0.0, 0
	for _, v := range m {
		if f, ok := parseFlexFloat(v); ok {
			total += f
			n++
		}
	}
	if n == 0 {
		return 0, true // key present with an empty error map means zero errors
	}
	return int(total), true
}

// readMemoryMiB reads a KiB-valued memory counter: first the PCI-directory
// attribute, then the per-card smi file ("vram: <n> KB").
func readMemoryMiB(pciDir, directFile, smiFile string) (int, bool) {
	if raw, err := discovery.ReadFileTrim(filepath.Join(pciDir, directFile)); err == nil {
		if kib, ok := parseKB(raw); ok {
			return int(kib / 1024), true
		}
	}
	if v, ok := readSMIKV(pciDir, smiFile)["vram"]; ok {
		if kib, ok := parseKB(v); ok {
			return int(kib / 1024), true
		}
	}
	return 0, false
}

func parseKB(raw string) (int64, bool) {
	f := strings.Fields(strings.TrimSpace(raw))
	if len(f) == 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// readShowCardName reads the bare card-name attribute ("MXC550").
func readShowCardName(pciDir string) string {
	raw, err := discovery.ReadFileTrim(filepath.Join(pciDir, "smi", "showcardname"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(raw)
}

func readShowTemp(pciDir string) (int, bool) {
	kv := readSMIKV(pciDir, "showtemp")
	v, ok := kv["hotspot"]
	if !ok {
		return 0, false
	}
	f, ok := parseFirstFloat(v)
	if !ok {
		return 0, false
	}
	// The sysfs attribute is in 0.01 °C units (4525 == 45.25 °C, matching
	// mx-smi's JSON hotspot field).
	return int(math.Round(f / 100)), true
}

func readShowClock(pciDir, key string) (int, bool) {
	kv := readSMIKV(pciDir, "showclocks")
	v, ok := kv[key]
	if !ok {
		return 0, false
	}
	return parseFirstInt(v)
}

func readSMIStringInt(pciDir, file string) (int, bool) {
	raw, err := discovery.ReadFileTrim(filepath.Join(pciDir, "smi", file))
	if err != nil {
		return 0, false
	}
	return parseFirstInt(raw)
}

func readSMIStringFloat(pciDir, file string) (float64, bool) {
	raw, err := discovery.ReadFileTrim(filepath.Join(pciDir, "smi", file))
	if err != nil {
		return 0, false
	}
	return parseFirstFloat(raw)
}

func parseFirstInt(s string) (int, bool) {
	f := strings.Fields(strings.TrimSpace(s))
	if len(f) == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(f[0])
	if err != nil {
		return 0, false
	}
	return n, true
}

func parseFirstFloat(s string) (float64, bool) {
	f := strings.Fields(strings.TrimSpace(s))
	if len(f) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// readSMIKV parses "key: value" lines from a per-card smi attribute.
func readSMIKV(pciDir, file string) map[string]string {
	out := map[string]string{}
	raw, err := discovery.ReadFileTrim(filepath.Join(pciDir, "smi", file))
	if err != nil {
		return out
	}
	for _, line := range strings.Split(raw, "\n") {
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		if key != "" {
			out[key] = val
		}
	}
	return out
}

func pcieGenFromSpeed(gt float64) int {
	switch {
	case gt >= 64:
		return 6
	case gt >= 32:
		return 5
	case gt >= 16:
		return 4
	case gt >= 8:
		return 3
	case gt >= 5:
		return 2
	case gt >= 2.5:
		return 1
	}
	return -1
}

func familyForModel(model string) string {
	m := strings.ToUpper(strings.TrimSpace(model))
	end := 0
	for end < len(m) && (m[end] < '0' || m[end] > '9') {
		end++
	}
	if end == 0 || end == len(m) {
		return ""
	}
	return m[:end]
}

func splitVersion(v string) (major, minor, patch string) {
	parts := strings.Split(v, ".")
	for i := range parts {
		if i > 0 {
			end := 0
			for end < len(parts[i]) && parts[i][end] >= '0' && parts[i][end] <= '9' {
				end++
			}
			parts[i] = parts[i][:end]
		}
	}
	if len(parts) > 0 {
		major = parts[0]
	}
	if len(parts) > 1 {
		minor = parts[1]
	}
	if len(parts) > 2 {
		patch = parts[2]
	}
	return major, minor, patch
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// Labels implements vendors.Vendor.
//
// Mirrors the official metax-gpu-label family derived from hardware/sysfs:
// metax-tech.com/gpu.{installed,product,memory,family,driver.major,minor,patch}.
// The official operator's runtime-configuration labels (maca.ready,
// runtime.ready, sriov) describe components this operator does not manage and
// are deliberately not claimed here.
func (a *Adapter) Labels(devices []vendors.Device) map[string]string {
	out := map[string]string{}
	if len(devices) == 0 {
		return out
	}
	count := len(vendors.Allocatable(devices))
	out["metax-tech.com/gpu.installed"] = boolStr(count > 0)
	if product := vendors.DominantLabel(devices, "product"); product != "" {
		out["metax-tech.com/gpu.product"] = product
	}
	if family := vendors.DominantLabel(devices, "family"); family != "" {
		out["metax-tech.com/gpu.family"] = family
	}
	if memory := vendors.DominantLabel(devices, "memory"); memory != "" {
		out["metax-tech.com/gpu.memory"] = memory
	}
	if ver := vendors.DominantLabel(devices, "driver-version"); ver != "" {
		major, minor, patch := splitVersion(ver)
		if major != "" {
			out["metax-tech.com/gpu.driver.major"] = major
		}
		if minor != "" {
			out["metax-tech.com/gpu.driver.minor"] = minor
		}
		if patch != "" {
			out["metax-tech.com/gpu.driver.patch"] = patch
		}
	}
	return out
}

// NativeResources implements vendors.NativeResourceProvider.
func (a *Adapter) NativeResources() []string { return []string{nativeResource} }

// PCIMatch implements vendors.MatchDescriber.
func (a *Adapter) PCIMatch() vendors.PCIMatch {
	return vendors.PCIMatch{VendorIDs: []string{pciVendorID}, Classes: discovery.DisplayClasses}
}

// Collect implements vendors.Vendor.
func (a *Adapter) Collect(_ context.Context, devices []vendors.Device) ([]vendors.Metric, error) {
	out := make([]vendors.Metric, 0, len(devices)*10)
	for _, d := range devices {
		l := map[string]string{"device": fmt.Sprintf("%d", d.Index), "uuid": d.UUID, "model": d.Model}
		if d.MemoryMiB > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_memory_total_bytes", Value: float64(d.MemoryMiB) * 1024 * 1024, Labels: l})
		}
		if d.Usage == nil {
			continue
		}
		u := d.Usage
		if u.MemoryUsedMiB >= 0 {
			out = append(out, vendors.Metric{Name: "accelerator_memory_used_bytes", Value: float64(u.MemoryUsedMiB) * 1024 * 1024, Labels: l})
		}
		addInt := func(name string, v int) {
			if v >= 0 {
				out = append(out, vendors.Metric{Name: name, Value: float64(v), Labels: l})
			}
		}
		addInt("accelerator_utilization_percent", u.UtilizationPct)
		addInt("accelerator_temperature_celsius", u.TemperatureC)
		addInt("accelerator_junction_temperature_celsius", u.JunctionTempC)
		addInt("accelerator_memory_temperature_celsius", u.MemoryTempC)
		addInt("accelerator_memory_copy_utilization_percent", u.MemoryCopyUtilPct)
		addInt("accelerator_pcie_link_width", u.PCIeLinkWidth)
		addInt("accelerator_pcie_link_gen", u.PCIeLinkGen)
		addInt("accelerator_retired_pages_pending", u.RetiredPagesPending)
		addInt("accelerator_xid_errors", u.XIDErrors)
		addInt("accelerator_ecc_uncorrected_total", u.ECCErrors)
		if u.SMClockMHz > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_gpu_clock_mhz", Value: float64(u.SMClockMHz), Labels: l})
		}
		if u.MemoryClockMHz > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_memory_clock_mhz", Value: float64(u.MemoryClockMHz), Labels: l})
		}
		if u.PowerWatts >= 0 {
			out = append(out, vendors.Metric{Name: "accelerator_power_watts", Value: u.PowerWatts, Labels: l})
		}
	}
	if len(out) == 0 {
		return nil, vendors.ErrUnsupported
	}
	return out, nil
}
