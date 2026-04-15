package agent

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/henrygd/beszel/internal/entities/system"
)

const (
	defaultNPUDriverPath = "/sys/bus/pci/drivers/intel_vpu"
)

// npuGeneration identifies the Intel CPU generation for display names.
type npuGeneration int

const (
	npuGenUnknown npuGeneration = iota
	npuGenMeteorLake
	npuGenArrowLake
	npuGenLunarLake
	npuGenPantherLake
)

func (g npuGeneration) String() string {
	switch g {
	case npuGenMeteorLake:
		return "Meteor Lake"
	case npuGenArrowLake:
		return "Arrow Lake"
	case npuGenLunarLake:
		return "Lunar Lake"
	case npuGenPantherLake:
		return "Panther Lake"
	default:
		return "Unknown"
	}
}

// npuPCIIDToGen maps NPU PCI device IDs to CPU generation.
var npuPCIIDToGen = map[string]npuGeneration{
	"0x7d1d": npuGenMeteorLake,
	"0xad1d": npuGenArrowLake,
	"0x643e": npuGenLunarLake,
	"0xb03e": npuGenPantherLake,
}

// NPUManager collects NPU metrics and provides them to the agent.
type NPUManager struct {
	sync.Mutex

	sysfsDir string // e.g. /sys/bus/pci/drivers/intel_vpu/0000:00:0b.0
	pciSlot  string
	gen      npuGeneration
	name     string // display name

	// Memory total (system RAM for integrated NPU), in MB.
	memTotalMB float64

	// Cumulative delta state for utilization
	prevBusyUs   uint64
	prevBusyTime time.Time
	prevBusySet  bool

	// Accumulated data for averaging
	npuData *system.NPUData
}

// hasIntelNPU returns true if the intel_vpu driver has a bound device.
func hasIntelNPU() bool {
	entries, err := os.ReadDir(defaultNPUDriverPath)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "0000:") {
			return true
		}
	}
	return false
}

// NewNPUManager creates and starts an NPU collector if an Intel NPU is present.
func NewNPUManager() (*NPUManager, error) {
	if !hasIntelNPU() {
		return nil, fmt.Errorf("no Intel NPU found")
	}

	nm := &NPUManager{}
	if err := nm.init(); err != nil {
		return nil, err
	}

	go nm.pollLoop()

	return nm, nil
}

// init discovers the NPU device and primes baseline counters.
func (nm *NPUManager) init() error {
	// Find the PCI slot
	slot, sysfsDir, err := discoverNPUSlot(defaultNPUDriverPath)
	if err != nil {
		return fmt.Errorf("NPU discovery failed: %w", err)
	}
	nm.pciSlot = slot
	nm.sysfsDir = sysfsDir

	// Detect generation from PCI device ID
	gen, pciID := detectNPUGeneration(sysfsDir)
	nm.gen = gen

	// Build display name
	if gen != npuGenUnknown {
		nm.name = fmt.Sprintf("Intel NPU (%s)", gen)
	} else {
		nm.name = fmt.Sprintf("Intel NPU (%s)", pciID)
	}

	// Read system memory total (NPU shares system RAM)
	nm.memTotalMB = readNPUMemTotalMB()

	// Initialize data struct
	nm.npuData = &system.NPUData{
		Name:        nm.name,
		MemoryTotal: nm.memTotalMB,
	}

	// Prime busy-time baseline
	if busyUs, err := readNPUBusyTimeUs(sysfsDir); err == nil {
		nm.prevBusyUs = busyUs
		nm.prevBusyTime = time.Now()
		nm.prevBusySet = true
	}

	slog.Info("NPU", "name", nm.name, "slot", slot)

	return nil
}

// pollLoop periodically reads NPU metrics.
func (nm *NPUManager) pollLoop() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		nm.collectOnce()
	}
}

// collectOnce reads all NPU sysfs counters once and accumulates results.
func (nm *NPUManager) collectOnce() {
	nm.Lock()
	defer nm.Unlock()

	// Utilization (delta-based from npu_busy_time_us)
	if busyUs, err := readNPUBusyTimeUs(nm.sysfsDir); err == nil {
		now := time.Now()
		if nm.prevBusySet {
			deltaUs := busyUs - nm.prevBusyUs
			intervalUs := uint64(now.Sub(nm.prevBusyTime).Microseconds())
			if intervalUs > 0 {
				util := float64(deltaUs) / float64(intervalUs) * 100.0
				if util > 100 {
					util = 100
				}
				if util < 0 {
					util = 0
				}
				nm.npuData.Usage += util
			}
		}
		nm.prevBusyUs = busyUs
		nm.prevBusyTime = now
		nm.prevBusySet = true
	}

	// Memory utilization (instantaneous, overwritten each sample)
	if memStr, err := readNPUMemoryUtilization(nm.sysfsDir); err == nil && memStr != "" {
		if bytes, ok := parseNPUMemoryBytes(memStr); ok {
			nm.npuData.MemoryUsed = float64(bytes) / (1024 * 1024) // bytes to MB
		}
	}

	nm.npuData.Count++
}

// GetCurrentData returns averaged NPU data since the last call, then resets accumulators.
func (nm *NPUManager) GetCurrentData() map[string]system.NPUData {
	nm.Lock()
	defer nm.Unlock()

	if nm.npuData.Count == 0 {
		// No samples yet; return last known data with zeroed accumulation fields
		return map[string]system.NPUData{
			"npu0": {
				Name:        nm.name,
				Usage:       0,
				MemoryUsed:  nm.npuData.MemoryUsed,
				MemoryTotal: nm.memTotalMB,
			},
		}
	}

	count := nm.npuData.Count

	result := system.NPUData{
		Name:        nm.name,
		Usage:       nm.npuData.Usage / count,
		MemoryUsed:  nm.npuData.MemoryUsed, // instantaneous, not accumulated
		MemoryTotal: nm.memTotalMB,
	}

	// Reset accumulators
	nm.npuData.Usage = 0
	nm.npuData.Count = 0

	return map[string]system.NPUData{"npu0": result}
}

// --- sysfs helper functions ---

// discoverNPUSlot finds the PCI device path under the intel_vpu driver.
func discoverNPUSlot(driverPath string) (slot string, sysfsDir string, err error) {
	entries, err := os.ReadDir(driverPath)
	if err != nil {
		return "", "", err
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "0000:") {
			return name, filepath.Join(driverPath, name), nil
		}
	}
	return "", "", fmt.Errorf("no NPU device bound to %s", driverPath)
}

// detectNPUGeneration reads the PCI device ID and maps it to a generation.
func detectNPUGeneration(sysfsDir string) (npuGeneration, string) {
	data, err := os.ReadFile(filepath.Join(sysfsDir, "device"))
	if err != nil {
		return npuGenUnknown, ""
	}
	pciID := strings.TrimSpace(string(data))
	if gen, ok := npuPCIIDToGen[pciID]; ok {
		return gen, pciID
	}
	return npuGenUnknown, pciID
}

// readNPUBusyTimeUs reads the cumulative NPU busy time in microseconds.
func readNPUBusyTimeUs(sysfsDir string) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(sysfsDir, "npu_busy_time_us"))
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
}

// readNPUMemoryUtilization reads the NPU memory usage string.
// Returns empty string if the file doesn't exist (pre-Panther Lake).
func readNPUMemoryUtilization(sysfsDir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(sysfsDir, "npu_memory_utilization"))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// parseNPUMemoryBytes parses the memory utilization string into bytes.
func parseNPUMemoryBytes(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	// Try plain number (bytes)
	if v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64); err == nil {
		return v, true
	}
	// Try "123 kB" / "123 MB" format
	parts := strings.Fields(s)
	if len(parts) == 2 {
		v, err := strconv.ParseUint(parts[0], 10, 64)
		if err != nil {
			return 0, false
		}
		switch strings.ToUpper(parts[1]) {
		case "KB", "KIB":
			return v * 1024, true
		case "MB", "MIB":
			return v * 1024 * 1024, true
		case "GB", "GIB":
			return v * 1024 * 1024 * 1024, true
		}
	}
	return 0, false
}

// readNPUMemTotalMB reads system MemTotal from /proc/meminfo and returns it in MB.
func readNPUMemTotalMB() float64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		kib, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		return float64(kib) / 1024 // KiB to MB
	}
	return 0
}
