package theader

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Query groups. The base fields are the minimum every SDK has supported; health
// and extended telemetry are requested together first and then dropped group by
// group when an older SDK rejects a property. A single unknown property makes
// ppu-smi reject the WHOLE query, so one invalid ECC name used to empty every
// metric on the node (cluster-c, ppu-smi 1.31 rejected the old spelling).
var (
	smiBaseFields = []string{
		"uuid", "minor_number", "memory.total", "memory.used",
		"utilization.ppu", "temperature.ppu",
	}
	smiHealthFields = []string{
		"ecc.errors.uncorrected.volatile.total",
		"ecc.errors.uncorrected.volatile.dram",
		"ecc.errors.uncorrected.aggregate.dram",
		"retired_pages.pending",
		"remapped_rows.failure",
		"xid.correctable.ppu_reset",
		"xid.correctable.os_reboot",
		"xid.correctable.cold_reboot",
	}
	smiExtendedFields = []string{
		"power.draw",
		"clocks.current.cu",
		"clocks.current.memory",
		"temperature.memory",
		"utilization.memory",
		"pcie.link.width.current",
		"pcie.link.gen.current",
	}
)

// smiRow is one parsed ppu-smi query row. Optional numeric fields use -1 for
// "not measured" (property absent or N/A), never 0: 0 °C / 0 W / 0 errors are
// real readings.
type smiRow struct {
	uuid            string
	minor           int
	memTotal        int
	memUsed         int
	util            int
	temp            int
	powerWatts      float64
	smClockMHz      int
	memClockMHz     int
	memTempC        int
	memUtilPct      int
	pcieWidth       int
	pcieGen         int
	eccUncorrected  int
	retiredPending  int
	remappedFailure int
	xidErrors       int
}

// querySMI runs ppu-smi once per call. Attempts degrade gracefully so a newer
// adapter still collects base metrics on an older SDK.
func querySMI(ctx context.Context, smiPath string) ([]smiRow, error) {
	base := smiBaseFields
	baseHealth := append(append([]string{}, base...), smiHealthFields...)
	baseExt := append(append([]string{}, base...), smiExtendedFields...)
	all := append(append([]string{}, baseHealth...), smiExtendedFields...)

	attempts := [][]string{all, baseHealth, baseExt, base}
	var lastErr error
	for _, fields := range attempts {
		rows, err := runSMI(ctx, smiPath, fields)
		if err == nil {
			return rows, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("ppu-smi query failed")
	}
	return nil, lastErr
}

func runSMI(ctx context.Context, smiPath string, fields []string) ([]smiRow, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, smiPath,
		"--query-ppu="+strings.Join(fields, ","), "--format=csv,noheader,nounits")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("run ppu-smi: %w", err)
	}
	return parseSMIRows(string(out), fields)
}

func parseSMIRows(out string, fields []string) ([]smiRow, error) {
	text := strings.TrimSpace(out)
	if text == "" {
		return nil, fmt.Errorf("ppu-smi returned no rows")
	}
	reader := csv.NewReader(strings.NewReader(text))
	reader.FieldsPerRecord = -1
	records, err := reader.ReadAll()
	if err != nil {
		return nil, err
	}

	idx := make(map[string]int, len(fields))
	for i, f := range fields {
		idx[f] = i
	}
	cell := func(r []string, name string) string {
		i, ok := idx[name]
		if !ok || i >= len(r) {
			return ""
		}
		return strings.TrimSpace(r[i])
	}

	rows := make([]smiRow, 0, len(records))
	for _, r := range records {
		if len(r) < 6 {
			continue
		}
		row := smiRow{
			uuid:            cell(r, "uuid"),
			minor:           -1,
			util:            -1,
			temp:            -1,
			powerWatts:      -1,
			smClockMHz:      -1,
			memClockMHz:     -1,
			memTempC:        -1,
			memUtilPct:      -1,
			pcieWidth:       -1,
			pcieGen:         -1,
			eccUncorrected:  -1,
			retiredPending:  -1,
			remappedFailure: -1,
			xidErrors:       -1,
		}
		if row.uuid == "" {
			continue
		}
		if v, ok := intOpt(cell(r, "minor_number")); ok {
			row.minor = v
		}
		row.memTotal, _ = intOpt(cell(r, "memory.total"))
		row.memUsed, _ = intOpt(cell(r, "memory.used"))
		if v, ok := intOpt(cell(r, "utilization.ppu")); ok {
			row.util = v
		}
		if v, ok := intOpt(cell(r, "temperature.ppu")); ok {
			row.temp = v
		}
		if v, ok := floatOpt(cell(r, "power.draw")); ok {
			row.powerWatts = v
		}
		if v, ok := intOpt(cell(r, "clocks.current.cu")); ok {
			row.smClockMHz = v
		}
		if v, ok := intOpt(cell(r, "clocks.current.memory")); ok {
			row.memClockMHz = v
		}
		if v, ok := intOpt(cell(r, "temperature.memory")); ok {
			row.memTempC = v
		}
		if v, ok := intOpt(cell(r, "utilization.memory")); ok {
			row.memUtilPct = v
		}
		if v, ok := intOpt(cell(r, "pcie.link.width.current")); ok {
			row.pcieWidth = v
		}
		if v, ok := intOpt(cell(r, "pcie.link.gen.current")); ok {
			row.pcieGen = v
		}

		// Uncorrected ECC: the total is preferred; older SDKs may only expose
		// the DRAM counter.
		if v, ok := intOpt(cell(r, "ecc.errors.uncorrected.volatile.total")); ok {
			row.eccUncorrected = v
		} else if v, ok := intOpt(cell(r, "ecc.errors.uncorrected.volatile.dram")); ok {
			row.eccUncorrected = v
		}
		if v, ok := intOpt(cell(r, "retired_pages.pending")); ok {
			row.retiredPending = v
		} else if v, ok := boolOpt(cell(r, "retired_pages.pending")); ok {
			// Some SDK builds spell this as Yes/No instead of a count.
			row.retiredPending = v
		}
		if v, ok := boolOpt(cell(r, "remapped_rows.failure")); ok {
			row.remappedFailure = v
		}
		anyXID := false
		xidHit := false
		for _, col := range []string{
			"xid.correctable.ppu_reset",
			"xid.correctable.os_reboot",
			"xid.correctable.cold_reboot",
		} {
			if v, ok := intOpt(cell(r, col)); ok {
				anyXID = true
				if v > 0 {
					xidHit = true
				}
			}
		}
		if anyXID {
			if xidHit {
				row.xidErrors = 1
			} else {
				row.xidErrors = 0
			}
		}

		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no usable rows in ppu-smi output")
	}
	return rows, nil
}

// intOpt parses an integer cell, tolerating the SDK's "[N/A]", "N/A" and empty
// spellings. "Yes"/"No" are not integers.
func intOpt(s string) (int, bool) {
	s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "[]"))
	if s == "" || strings.EqualFold(s, "N/A") {
		return 0, false
	}
	if i := strings.IndexAny(s, " "); i > 0 {
		s = s[:i]
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		// Some columns are decimal (e.g. power); only accept an exact integer.
		return 0, false
	}
	return n, true
}

func floatOpt(s string) (float64, bool) {
	s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "[]"))
	if s == "" || strings.EqualFold(s, "N/A") {
		return 0, false
	}
	if i := strings.IndexAny(s, " "); i > 0 {
		s = s[:i]
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

func boolOpt(s string) (int, bool) {
	s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "[]"))
	switch strings.ToLower(s) {
	case "yes", "true", "enabled", "1":
		return 1, true
	case "no", "false", "disabled", "0":
		return 0, true
	}
	return 0, false
}

// listDirs returns the directory children of base, sorted.
func listDirs(base string) ([]string, error) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, filepath.Join(base, e.Name()))
		}
	}
	return out, nil
}
