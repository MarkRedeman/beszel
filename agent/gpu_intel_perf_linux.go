//go:build linux

package agent

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// intelEngineCounter is a pair of perf fds for one GPU engine.
//
// Xe: two counters per engine (active-ticks + total-ticks). Busy = dAct/dTot.
// i915: one counter per engine (busy nanoseconds). Busy = dBusy_ns / dWall_ns.
type intelEngineCounter struct {
	label    string
	activeFd int
	totalFd  int // -1 on i915

	prevAct   uint64
	prevTot   uint64    // unused on i915
	prevWall  time.Time // unused on xe
	prevValid bool
}

// intelPerfReader manages perf_event_open fds for Intel GPU engine utilization.
type intelPerfReader struct {
	driver   string // "xe" or "i915"
	cpu      int
	counters []*intelEngineCounter
}

// --- Entry point ---

func discoverIntelPerfReader(driver, pciSlot string) (*intelPerfReader, error) {
	pmuDir, err := findIntelPMUDir(driver, pciSlot)
	if err != nil {
		return nil, err
	}

	typeStr, err := readTrimmedFile(filepath.Join(pmuDir, "type"))
	if err != nil {
		return nil, fmt.Errorf("read PMU type: %w", err)
	}
	pmuType64, err := strconv.ParseUint(typeStr, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("parse PMU type %q: %w", typeStr, err)
	}
	pmuType := uint32(pmuType64)

	cpu := 0
	if maskStr, err := readTrimmedFile(filepath.Join(pmuDir, "cpumask")); err == nil && maskStr != "" {
		cpu = firstCPUInPerfMask(maskStr)
	}

	format, err := readIntelPMUFormat(filepath.Join(pmuDir, "format"))
	if err != nil {
		return nil, fmt.Errorf("read PMU format: %w", err)
	}

	r := &intelPerfReader{driver: driver, cpu: cpu}

	if driver == "xe" {
		if err := r.initXeCounters(pmuDir, pmuType, format); err != nil {
			r.Close()
			return nil, err
		}
	} else {
		if err := r.initI915Counters(pmuDir, pmuType, format); err != nil {
			r.Close()
			return nil, err
		}
	}

	if len(r.counters) == 0 {
		return nil, fmt.Errorf("no usable engine counters under %s", pmuDir)
	}
	return r, nil
}

// --- PMU format/event parsing ---

type intelBitRange struct{ lo, hi uint }
type intelPMUFormat map[string]intelBitRange

func readIntelPMUFormat(formatDir string) (intelPMUFormat, error) {
	entries, err := os.ReadDir(formatDir)
	if err != nil {
		return nil, err
	}
	out := intelPMUFormat{}
	for _, e := range entries {
		raw, err := readTrimmedFile(filepath.Join(formatDir, e.Name()))
		if err != nil {
			continue
		}
		br, err := parseIntelConfigBitRange(raw)
		if err != nil {
			continue
		}
		out[e.Name()] = br
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no parseable format files in %s", formatDir)
	}
	return out, nil
}

// parseIntelConfigBitRange parses "config:20-27" or "config:5".
func parseIntelConfigBitRange(s string) (intelBitRange, error) {
	const prefix = "config:"
	if !strings.HasPrefix(s, prefix) {
		return intelBitRange{}, fmt.Errorf("expected %q prefix, got %q", prefix, s)
	}
	rest := s[len(prefix):]
	if i := strings.Index(rest, "-"); i >= 0 {
		lo, err := strconv.ParseUint(rest[:i], 10, 32)
		if err != nil {
			return intelBitRange{}, err
		}
		hi, err := strconv.ParseUint(rest[i+1:], 10, 32)
		if err != nil {
			return intelBitRange{}, err
		}
		return intelBitRange{lo: uint(lo), hi: uint(hi)}, nil
	}
	n, err := strconv.ParseUint(rest, 10, 32)
	if err != nil {
		return intelBitRange{}, err
	}
	return intelBitRange{lo: uint(n), hi: uint(n)}, nil
}

// parseIntelEventFile reads a "k1=v1,k2=v2" event file and packs each value
// into the corresponding bit range.
func parseIntelEventFile(path string, format intelPMUFormat) (uint64, error) {
	raw, err := readTrimmedFile(path)
	if err != nil {
		return 0, err
	}
	var cfg uint64
	for _, part := range strings.Split(raw, ",") {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.TrimSpace(kv[0])
		v := strings.TrimSpace(kv[1])
		v = strings.TrimPrefix(v, "0x")
		n, err := strconv.ParseUint(v, 16, 64)
		if err != nil {
			return 0, fmt.Errorf("%s: parse %s=%s: %w", path, k, v, err)
		}
		if k == "config" {
			cfg |= n
			continue
		}
		br, ok := format[k]
		if !ok {
			return 0, fmt.Errorf("%s: unknown PMU format field %q", path, k)
		}
		cfg |= setIntelBits(n, br)
	}
	return cfg, nil
}

func setIntelBits(value uint64, br intelBitRange) uint64 {
	width := br.hi - br.lo + 1
	mask := (uint64(1) << width) - 1
	return (value & mask) << br.lo
}

// --- Xe driver ---

// xeEngineClassIDs maps engine class names to drm_xe_engine_class values.
var xeEngineClassIDs = map[string]uint64{
	"rcs":  0, // RENDER
	"bcs":  1, // COPY
	"vcs":  2, // VIDEO_DECODE
	"vecs": 3, // VIDEO_ENHANCE
	"ccs":  4, // COMPUTE
}

func (r *intelPerfReader) initXeCounters(pmuDir string, pmuType uint32, format intelPMUFormat) error {
	for _, f := range []string{"engine_class", "engine_instance", "gt"} {
		if _, ok := format[f]; !ok {
			return fmt.Errorf("xe PMU missing format field %q", f)
		}
	}
	classBR := format["engine_class"]
	instBR := format["engine_instance"]
	gtBR := format["gt"]

	activeBase, err := parseIntelEventFile(filepath.Join(pmuDir, "events", "engine-active-ticks"), format)
	if err != nil {
		return fmt.Errorf("engine-active-ticks: %w", err)
	}
	totalBase, err := parseIntelEventFile(filepath.Join(pmuDir, "events", "engine-total-ticks"), format)
	if err != nil {
		return fmt.Errorf("engine-total-ticks: %w", err)
	}

	type engineSlot struct {
		label   string
		classID uint64
		gtID    uint64
	}
	var slots []engineSlot

	// Discover engines from sysfs
	gtDirs, _ := filepath.Glob("/sys/class/drm/card*/device/tile*/gt*/engines")
	for _, engDir := range gtDirs {
		gtName := filepath.Base(filepath.Dir(engDir))
		var gtID uint64
		if strings.HasPrefix(gtName, "gt") {
			if n, err := strconv.ParseUint(gtName[2:], 10, 64); err == nil {
				gtID = n
			}
		}
		entries, err := os.ReadDir(engDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			classID, ok := xeEngineClassIDs[e.Name()]
			if !ok {
				continue
			}
			slots = append(slots, engineSlot{
				label:   e.Name() + "0",
				classID: classID,
				gtID:    gtID,
			})
		}
	}
	if len(slots) == 0 {
		return fmt.Errorf("no engines found under /sys/class/drm/card*/device/tile*/gt*/engines/")
	}

	attrSize := uint32(unsafe.Sizeof(unix.PerfEventAttr{}))
	for _, sl := range slots {
		extra := setIntelBits(sl.classID, classBR) | setIntelBits(0, instBR) | setIntelBits(sl.gtID, gtBR)
		actCfg := activeBase | extra
		totCfg := totalBase | extra

		actAttr := unix.PerfEventAttr{Type: pmuType, Size: attrSize, Config: actCfg}
		actFd, err := unix.PerfEventOpen(&actAttr, -1, r.cpu, -1, unix.PERF_FLAG_FD_CLOEXEC)
		if err != nil {
			continue // Engine not present on this SKU
		}
		totAttr := unix.PerfEventAttr{Type: pmuType, Size: attrSize, Config: totCfg}
		totFd, err := unix.PerfEventOpen(&totAttr, -1, r.cpu, -1, unix.PERF_FLAG_FD_CLOEXEC)
		if err != nil {
			_ = unix.Close(actFd)
			continue
		}
		r.counters = append(r.counters, &intelEngineCounter{
			label:    sl.label,
			activeFd: actFd,
			totalFd:  totFd,
		})
	}
	return nil
}

// --- i915 driver ---

func (r *intelPerfReader) initI915Counters(pmuDir string, pmuType uint32, format intelPMUFormat) error {
	entries, err := os.ReadDir(filepath.Join(pmuDir, "events"))
	if err != nil {
		return err
	}
	attrSize := uint32(unsafe.Sizeof(unix.PerfEventAttr{}))
	for _, e := range entries {
		name := e.Name()
		// Skip metadata files and non-busy events
		if strings.Contains(name, ".") || !strings.HasSuffix(name, "-busy") {
			continue
		}
		cfg, err := parseIntelEventFile(filepath.Join(pmuDir, "events", name), format)
		if err != nil {
			continue
		}
		attr := unix.PerfEventAttr{Type: pmuType, Size: attrSize, Config: cfg}
		fd, err := unix.PerfEventOpen(&attr, -1, r.cpu, -1, unix.PERF_FLAG_FD_CLOEXEC)
		if err != nil {
			continue
		}
		r.counters = append(r.counters, &intelEngineCounter{
			label:    strings.TrimSuffix(name, "-busy"),
			activeFd: fd,
			totalFd:  -1,
		})
	}
	return nil
}

// --- PMU directory discovery ---

func findIntelPMUDir(driver, pciSlot string) (string, error) {
	if driver != "xe" {
		p := "/sys/bus/event_source/devices/i915"
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("no i915 PMU at %s", p)
	}
	// Try exact xe_<slot> PMU first
	candidate := "/sys/bus/event_source/devices/xe_" + strings.ReplaceAll(pciSlot, ":", "_")
	if _, err := os.Stat(candidate); err == nil {
		return candidate, nil
	}
	// Fall back to any xe_* PMU
	matches, _ := filepath.Glob("/sys/bus/event_source/devices/xe_*")
	if len(matches) == 0 {
		return "", fmt.Errorf("no xe PMU under /sys/bus/event_source/devices/")
	}
	return matches[0], nil
}

func firstCPUInPerfMask(mask string) int {
	for i := 0; i < len(mask); i++ {
		c := mask[i]
		if c >= '0' && c <= '9' {
			j := i
			for j < len(mask) && mask[j] >= '0' && mask[j] <= '9' {
				j++
			}
			n, _ := strconv.Atoi(mask[i:j])
			return n
		}
	}
	return 0
}

// --- Counter reading ---

// readEngineBusy returns per-engine busy fraction (0..1) since the previous call.
// The first call primes baselines and returns an empty map.
func (r *intelPerfReader) readEngineBusy() map[string]float64 {
	out := map[string]float64{}
	var buf [8]byte
	now := time.Now()

	for _, ec := range r.counters {
		actRaw, ok := readIntelPerfUint64(ec.activeFd, buf[:])
		if !ok {
			continue
		}

		var frac float64
		if r.driver == "xe" {
			totRaw, ok := readIntelPerfUint64(ec.totalFd, buf[:])
			if !ok {
				continue
			}
			if ec.prevValid {
				dAct := actRaw - ec.prevAct
				dTot := totRaw - ec.prevTot
				if dTot > 0 {
					frac = float64(dAct) / float64(dTot)
				}
			}
			ec.prevAct = actRaw
			ec.prevTot = totRaw
		} else {
			// i915: dBusy_ns / dWall_ns
			if ec.prevValid {
				var dAct uint64
				if actRaw >= ec.prevAct {
					dAct = actRaw - ec.prevAct
				}
				dWallNs := uint64(now.Sub(ec.prevWall).Nanoseconds())
				if dWallNs > 0 {
					frac = float64(dAct) / float64(dWallNs)
				}
			}
			ec.prevAct = actRaw
			ec.prevWall = now
		}

		if ec.prevValid {
			if frac < 0 {
				frac = 0
			}
			if frac > 1 {
				frac = 1
			}
			out[ec.label] = frac
		}
		ec.prevValid = true
	}
	return out
}

func readIntelPerfUint64(fd int, buf []byte) (uint64, bool) {
	if fd <= 0 {
		return 0, false
	}
	n, err := unix.Read(fd, buf)
	if err != nil || n != 8 {
		return 0, false
	}
	return binary.LittleEndian.Uint64(buf), true
}

// Close releases all perf fds.
func (r *intelPerfReader) Close() {
	if r == nil {
		return
	}
	for _, ec := range r.counters {
		if ec.activeFd > 0 {
			_ = unix.Close(ec.activeFd)
			ec.activeFd = 0
		}
		if ec.totalFd > 0 {
			_ = unix.Close(ec.totalFd)
			ec.totalFd = 0
		}
	}
	r.counters = nil
}

// readTrimmedFile reads a file and returns its trimmed content.
func readTrimmedFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}
