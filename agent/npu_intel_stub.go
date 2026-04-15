//go:build !linux

package agent

import (
	"fmt"

	"github.com/henrygd/beszel/internal/entities/system"
)

// NPUManager is a stub on non-Linux platforms.
type NPUManager struct{}

// hasIntelNPU returns false on non-Linux platforms.
func hasIntelNPU() bool {
	return false
}

// NewNPUManager is not supported on non-Linux platforms.
func NewNPUManager() (*NPUManager, error) {
	return nil, fmt.Errorf("NPU monitoring is only supported on Linux")
}

// GetCurrentData returns nil on non-Linux platforms.
func (nm *NPUManager) GetCurrentData() map[string]system.NPUData {
	return nil
}
