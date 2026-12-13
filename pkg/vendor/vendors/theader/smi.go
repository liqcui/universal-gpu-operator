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

// smiRow is one row of `ppu-smi --query-ppu`.
type smiRow struct {
	uuid     string
	minor    int
	memTotal int
	memUsed  int
	util     int
	temp     int
	ecc      int
}

// querySMI runs ppu-smi once per call. It is only invoked when the agent was
// given --sdk-path, because the binary lives in the SAIL SDK which a scratch
// image cannot execute without mounting the host SDK.
func querySMI(ctx context.Context, smiPath string) ([]smiRow, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	fields := []string{
		"uuid", "minor_number", "memory.total", "memory.used",
		"utilization.ppu", "temperature.ppu",
		"ecc.volatile.uncorrected.aggregate.total",
	}
	cmd := exec.CommandContext(ctx, smiPath,
		"--query-ppu="+strings.Join(fields, ","), "--format=csv,noheader,nounits")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("run ppu-smi: %w", err)
	}

	reader := csv.NewReader(strings.NewReader(strings.TrimSpace(string(out))))
	reader.FieldsPerRecord = -1
	rows, err := reader.ReadAll()
	if err != nil {
		return nil, err
	}

	result := make([]smiRow, 0, len(rows))
	for _, r := range rows {
		if len(r) < 6 {
			continue
		}
		row := smiRow{
			uuid:     strings.TrimSpace(r[0]),
			minor:    atoi(r[1]),
			memTotal: atoi(r[2]),
			memUsed:  atoi(r[3]),
			util:     atoi(r[4]),
			temp:     atoi(r[5]),
		}
		if len(r) > 6 {
			row.ecc = atoi(r[6])
		}
		result = append(result, row)
	}
	return result, nil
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

// atoi tolerates "[N/A]", "N/A" and empty cells, which the SDK emits for
// unsupported columns.
func atoi(s string) int {
	s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "[]"))
	if s == "" || strings.EqualFold(s, "N/A") {
		return 0
	}
	if i := strings.IndexAny(s, " "); i > 0 {
		s = s[:i]
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}
