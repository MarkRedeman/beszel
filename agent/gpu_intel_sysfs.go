package agent

import (
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/henrygd/beszel/agent/utils"
	"github.com/henrygd/beszel/internal/entities/system"
)

const (
	drmBasePath       = "/sys/class/drm"
	intelVendorID     = "0x8086"
	sysfsCollectorCmd = "intel_sysfs" // pseudo-command name for the collector
)

// intelGPUCard holds discovered paths for an Intel GPU via sysfs/DRM.
type intelGPUCard struct {
	cardName  string // e.g. "card0"
	deviceDir string // e.g. /sys/class/drm/card0/device
	pciID     string // e.g. "0xb0a0"
	pciSlot   string // e.g. "0000:00:02.0"
	driver    string // "xe" or "i915"
}

// intelFreqReader reads GT frequency from sysfs (Xe driver).
type intelFreqReader struct {
	freqDir string // e.g. .../tile0/gt0/freq0/
}

// intelI915FreqReader reads frequency from i915 sysfs attributes.
type intelI915FreqReader struct {
	cardDir string // e.g. /sys/class/drm/card0
}

// intelHwmonReader reads GPU temperature from hwmon.
type intelHwmonReader struct {
	hwmonDir string
}

// intelRaplUncore reads GPU power from the RAPL "uncore" domain.
type intelRaplUncore struct {
	energyPath string // .../intel-rapl:N:M/energy_uj
	maxRange   uint64
}

// intelSysfsCollector combines all sysfs-based Intel GPU metrics collection.
type intelSysfsCollector struct {
	card *intelGPUCard

	// Frequency readers (at most one is non-nil)
	xeFreq   *intelFreqReader
	i915Freq *intelI915FreqReader

	// hwmon (may be nil)
	hwmon *intelHwmonReader

	// RAPL uncore power (may be nil)
	rapl           *intelRaplUncore
	prevEnergyUj   uint64
	prevEnergyTime time.Time
	prevEnergySet  bool

	// perf engine-busy (may be nil)
	perf *intelPerfReader
}

// discoverIntelGPUCard scans /sys/class/drm/card* for the first Intel GPU.
func discoverIntelGPUCard() (*intelGPUCard, error) {
	entries, err := os.ReadDir(drmBasePath)
	if err != nil {
		return nil, err
	}

	for _, e := range entries {
		name := e.Name()
		// Skip render nodes and sub-connectors like "card0-DP-1"
		if !strings.HasPrefix(name, "card") || strings.Contains(name, "-") {
			continue
		}

		deviceDir := filepath.Join(drmBasePath, name, "device")

		vendor, err := utils.ReadStringFileLimited(filepath.Join(deviceDir, "vendor"), 64)
		if err != nil || vendor != intelVendorID {
			continue
		}

		// Check it's a GPU (display class 0x03xxxx)
		class := utils.ReadStringFile(filepath.Join(deviceDir, "class"))
		if class != "" && !strings.HasPrefix(class, "0x03") {
			continue
		}

		pciID := utils.ReadStringFile(filepath.Join(deviceDir, "device"))

		// PCI slot from symlink target
		pciSlot := ""
		if link, err := os.Readlink(deviceDir); err == nil {
			pciSlot = filepath.Base(link)
		}

		// Detect kernel driver
		driver := "unknown"
		if link, err := os.Readlink(filepath.Join(deviceDir, "driver")); err == nil {
			driver = filepath.Base(link)
		}

		return &intelGPUCard{
			cardName:  name,
			deviceDir: deviceDir,
			pciID:     pciID,
			pciSlot:   pciSlot,
			driver:    driver,
		}, nil
	}

	return nil, os.ErrNotExist
}

// hasIntelSysfs returns true if an Intel GPU is found via DRM sysfs.
func hasIntelSysfs() bool {
	card, err := discoverIntelGPUCard()
	return err == nil && card != nil
}

// --- Frequency discovery ---

func discoverXeFreqDir(deviceDir string) *intelFreqReader {
	// Xe path: tile*/gt*/freq0/
	for _, glob := range []string{
		filepath.Join(deviceDir, "tile*", "gt*", "freq0"),
		filepath.Join(deviceDir, "gt", "gt*", "freq0"),
	} {
		matches, _ := filepath.Glob(glob)
		if len(matches) > 0 {
			return &intelFreqReader{freqDir: matches[0]}
		}
	}
	return nil
}

func (f *intelFreqReader) readMHz(attr string) (float64, bool) {
	raw := utils.ReadStringFile(filepath.Join(f.freqDir, attr))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func discoverI915FreqReader(cardName string) *intelI915FreqReader {
	cardDir := filepath.Join(drmBasePath, cardName)
	if utils.FileExists(filepath.Join(cardDir, "gt_act_freq_mhz")) {
		return &intelI915FreqReader{cardDir: cardDir}
	}
	return nil
}

func (f *intelI915FreqReader) readMHz(attr string) (float64, bool) {
	raw := utils.ReadStringFile(filepath.Join(f.cardDir, attr))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// --- Hwmon discovery ---

func discoverIntelHwmon(deviceDir string) *intelHwmonReader {
	hwmonParent := filepath.Join(deviceDir, "hwmon")
	entries, err := os.ReadDir(hwmonParent)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "hwmon") {
			return &intelHwmonReader{
				hwmonDir: filepath.Join(hwmonParent, e.Name()),
			}
		}
	}
	return nil
}

func (h *intelHwmonReader) readTemperatureC() (float64, bool) {
	for _, attr := range []string{"temp1_input", "temp2_input"} {
		raw := utils.ReadStringFile(filepath.Join(h.hwmonDir, attr))
		if raw == "" {
			continue
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			continue
		}
		return float64(v) / 1000.0, true
	}
	return 0, false
}

// --- RAPL uncore discovery ---

func discoverIntelRaplUncore() *intelRaplUncore {
	zones, err := filepath.Glob("/sys/class/powercap/intel-rapl:*:*")
	if err != nil || len(zones) == 0 {
		return nil
	}
	for _, z := range zones {
		name := utils.ReadStringFile(filepath.Join(z, "name"))
		if name != "uncore" {
			continue
		}
		energyPath := filepath.Join(z, "energy_uj")
		if _, ok := utils.ReadUintFile(energyPath); !ok {
			continue
		}
		maxRange, _ := utils.ReadUintFile(filepath.Join(z, "max_energy_range_uj"))
		return &intelRaplUncore{energyPath: energyPath, maxRange: maxRange}
	}
	return nil
}

func (r *intelRaplUncore) readEnergyUj() (uint64, bool) {
	return utils.ReadUintFile(r.energyPath)
}

// --- Main sysfs collector ---

// initIntelSysfsCollector discovers all available sysfs/perf interfaces for the Intel GPU.
func initIntelSysfsCollector() (*intelSysfsCollector, error) {
	card, err := discoverIntelGPUCard()
	if err != nil {
		return nil, err
	}

	c := &intelSysfsCollector{card: card}

	// Frequency
	c.xeFreq = discoverXeFreqDir(card.deviceDir)
	if c.xeFreq != nil {
		slog.Debug("Intel GPU: Xe frequency sysfs", "path", c.xeFreq.freqDir)
	} else {
		c.i915Freq = discoverI915FreqReader(card.cardName)
		if c.i915Freq != nil {
			slog.Debug("Intel GPU: i915 frequency sysfs", "path", c.i915Freq.cardDir)
		}
	}

	// Hwmon temperature
	c.hwmon = discoverIntelHwmon(card.deviceDir)
	if c.hwmon != nil {
		slog.Debug("Intel GPU: hwmon", "path", c.hwmon.hwmonDir)
	}

	// RAPL uncore power
	c.rapl = discoverIntelRaplUncore()
	if c.rapl != nil {
		slog.Debug("Intel GPU: RAPL uncore", "path", c.rapl.energyPath)
	}

	// Perf engine-busy counters
	if perf, err := discoverIntelPerfReader(card.driver, card.pciSlot); err != nil {
		slog.Debug("Intel GPU: perf unavailable", "err", err)
	} else {
		c.perf = perf
		// Prime baselines (first read returns empty)
		_ = c.perf.readEngineBusy()
		slog.Debug("Intel GPU: perf engines", "count", len(c.perf.counters))
	}

	slog.Info("Intel GPU sysfs collector initialized",
		"card", card.cardName,
		"driver", card.driver,
		"pci_id", card.pciID,
		"has_freq", c.xeFreq != nil || c.i915Freq != nil,
		"has_hwmon", c.hwmon != nil,
		"has_rapl", c.rapl != nil,
		"has_perf", c.perf != nil,
	)
	return c, nil
}

// collectOnce gathers one sample of all sysfs metrics and updates the GPUManager.
func (c *intelSysfsCollector) collectOnce(gm *GPUManager) bool {
	gm.Lock()
	defer gm.Unlock()

	id := "i0"
	gpuData, ok := gm.GpuDataMap[id]
	if !ok {
		name := "Intel GPU"
		if c.card.pciID != "" {
			name = "Intel GPU (" + c.card.pciID + ")"
		}
		gpuData = &system.GPUData{Name: name, Engines: make(map[string]float64)}
		gm.GpuDataMap[id] = gpuData
	}

	// Temperature (instantaneous - overwritten each sample)
	if c.hwmon != nil {
		if temp, ok := c.hwmon.readTemperatureC(); ok {
			gpuData.Temperature = temp
		}
	}

	// RAPL uncore power (delta-based, accumulated)
	if c.rapl != nil {
		if uj, ok := c.rapl.readEnergyUj(); ok {
			now := time.Now()
			if c.prevEnergySet {
				var dUj uint64
				if uj >= c.prevEnergyUj {
					dUj = uj - c.prevEnergyUj
				} else if c.rapl.maxRange > 0 {
					// Counter wrapped
					dUj = (c.rapl.maxRange - c.prevEnergyUj) + uj
				}
				dT := now.Sub(c.prevEnergyTime).Seconds()
				if dT > 0 {
					watts := float64(dUj) / 1e6 / dT
					gpuData.Power += watts
				}
			}
			c.prevEnergyUj = uj
			c.prevEnergyTime = now
			c.prevEnergySet = true
		}
	}

	// Engine busy utilization (delta-based via perf_event_open)
	if c.perf != nil {
		busy := c.perf.readEngineBusy()
		if len(busy) > 0 {
			if gpuData.Engines == nil {
				gpuData.Engines = make(map[string]float64, len(busy))
			}
			for label, frac := range busy {
				friendly := engineFriendlyName(label)
				gpuData.Engines[friendly] += frac * 100
			}
		}
	}

	gpuData.Count++
	return true
}

// engineFriendlyName maps raw engine labels (rcs0, bcs0, ...) to display names.
func engineFriendlyName(label string) string {
	// Strip instance number suffix for matching
	key := strings.TrimRightFunc(label, func(r rune) bool {
		return r >= '0' && r <= '9'
	})
	switch key {
	case "rcs":
		return "Render/3D"
	case "bcs":
		return "Blitter"
	case "vcs":
		return "Video"
	case "vecs":
		return "VideoEnhance"
	case "ccs":
		return "Compute"
	default:
		return label
	}
}

// collectIntelSysfsStats runs the polling loop for the sysfs collector.
func (gm *GPUManager) collectIntelSysfsStats() error {
	c, err := initIntelSysfsCollector()
	if err != nil {
		return err
	}

	pollInterval := 3 * time.Second
	hadData := false

	for {
		if c.collectOnce(gm) {
			hadData = true
		}
		// If we've never gotten data after the first attempt, bail out
		if !hadData {
			if c.perf != nil {
				c.perf.Close()
			}
			return errNoValidData
		}
		time.Sleep(pollInterval)
	}
}

// startIntelSysfsCollector starts the sysfs-based Intel GPU collector in a goroutine.
func (gm *GPUManager) startIntelSysfsCollector() bool {
	// Pre-check: can we discover the GPU?
	if _, err := discoverIntelGPUCard(); err != nil {
		slog.Warn("Intel sysfs collector: no Intel GPU found", "err", err)
		return false
	}

	go func() {
		failures := 0
		for {
			if err := gm.collectIntelSysfsStats(); err != nil {
				failures++
				if failures > maxFailureRetries {
					slog.Warn("Intel sysfs collector: too many failures, stopping", "err", err)
					break
				}
				slog.Warn("Intel sysfs collector error, retrying", "err", err)
				time.Sleep(retryWaitTime)
				continue
			}
		}
	}()
	return true
}
