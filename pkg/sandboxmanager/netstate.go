/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package sandboxmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	// DefaultNetStateFile is the default path to the TAP pool state JSON file.
	DefaultNetStateFile = "/var/lib/sandbox-pool/sandbox-net-state.json"

	// SlotStatusCreating indicates a TAP slot has been reserved and the sandbox is starting.
	SlotStatusCreating = "creating"
	SlotStatusFree     = "free"
	SlotStatusRunning  = "running"
	// SlotStatusReady is the public API status, not the proxy's route state.
	SlotStatusReady = "ready"
)

var (
	// ErrNoFreeTAPSlot is returned when all pre-created TAP slots are occupied.
	ErrNoFreeTAPSlot = errors.New("no free tap slot available")
	// ErrInsufficientResources is returned when requested sandbox resources exceed remaining SandboxNode allocatable quota.
	ErrInsufficientResources = errors.New("insufficient sandbox resources")
	// ErrNodeNotReady is returned when the local SandboxNode placeholder reservation is not yet ready.
	ErrNodeNotReady = errors.New("sandbox node is not ready")
	// ErrDuplicateSandboxID is returned when a sandbox with the same ID already holds a slot.
	ErrDuplicateSandboxID = errors.New("sandbox id already exists")
	// ErrSandboxNotFound is returned when the target sandbox does not exist in containerd or net state.
	ErrSandboxNotFound = errors.New("sandbox not found")
)

// NetState is initialized by sandbox-net-init and watched by sandbox-proxy.
type NetState struct {
	Slots []SandboxRecord `json:"slots"`
}

// SandboxRecord describes one preconfigured network namespace and its current tenant.
type SandboxRecord struct {
	Slot          int     `json:"slot"`
	NetNS         string  `json:"netns"`
	VethName      string  `json:"veth_name"`
	VethIP        string  `json:"veth_ip"`
	VMPort        string  `json:"vm_port"`
	SandboxID     *string `json:"sandbox_id"`
	VMIP          *string `json:"vm_ip"`
	MAC           *string `json:"mac"`
	Status        string  `json:"status"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
	LastHeartbeat string  `json:"last_heartbeat"`
}

// SandboxResource records CPU (millicores) and memory (bytes) committed to a sandbox.
type SandboxResource struct {
	CPUMilli    int64
	MemoryBytes int64
}

// NetStateStore manages concurrent read/write access to sandbox-net-state.json,
// local sandbox resource accounting (CommittedResourcesProvider), and remaining-quota admission checks.
type NetStateStore struct {
	mu               sync.Mutex
	path             string
	nodeIP           string
	allocatableReady bool
	allocatableCPU   int64
	allocatableMem   int64
	committed        map[string]SandboxResource
}

// NewNetStateStore creates a NetStateStore backed by the given JSON file path.
func NewNetStateStore(path string) *NetStateStore {
	if path == "" {
		path = DefaultNetStateFile
	}
	return &NetStateStore{
		path:      path,
		committed: make(map[string]SandboxResource),
	}
}

// SetNodeIP caches the local physical node's primary IP observed by the reconciler.
func (s *NetStateStore) SetNodeIP(nodeIP string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodeIP = nodeIP
}

// NodeIP returns the cached local physical node IP.
func (s *NetStateStore) NodeIP() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nodeIP
}

// SetAllocatable updates the local SandboxNode's effective allocatable quota observed by the reconciler.
func (s *NetStateStore) SetAllocatable(cpuMilli, memBytes int64, ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allocatableReady = ready
	if ready {
		s.allocatableCPU = cpuMilli
		s.allocatableMem = memBytes
	} else {
		s.allocatableCPU = 0
		s.allocatableMem = 0
	}
}

// RestoreCommitted replaces the in-memory resource ledger with entries recovered from containerd on startup.
func (s *NetStateStore) RestoreCommitted(entries map[string]SandboxResource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.committed = make(map[string]SandboxResource, len(entries))
	for id, res := range entries {
		s.committed[id] = res
	}
}

// GetCommittedResources implements CommittedResourcesProvider by summing CPU and memory
// committed to all currently tracked sandboxes in the local resource ledger.
func (s *NetStateStore) GetCommittedResources(_ context.Context) corev1.ResourceList {
	s.mu.Lock()
	defer s.mu.Unlock()

	cpuMilli, memBytes := s.committedTotalsLocked()
	return corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewMilliQuantity(cpuMilli, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(memBytes, resource.BinarySI),
	}
}

func (s *NetStateStore) committedTotalsLocked() (cpuMilli int64, memBytes int64) {
	for _, res := range s.committed {
		if res.CPUMilli > 0 {
			cpuMilli += res.CPUMilli
		}
		if res.MemoryBytes > 0 {
			memBytes += res.MemoryBytes
		}
	}
	return cpuMilli, memBytes
}

// AllocateSlot checks remaining SandboxNode quota, picks the first free TAP slot,
// marks it as creating for sandboxID, persists the TAP state file, records the sandbox
// in the local resource ledger, and returns the allocated slot.
func (s *NetStateStore) AllocateSlot(sandboxID string, reqCPUMilli, reqMemBytes int64, vmIP string, port int) (SandboxRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.allocatableReady || s.allocatableCPU <= 0 || s.allocatableMem <= 0 {
		return SandboxRecord{}, ErrNodeNotReady
	}
	if ip, err := netip.ParseAddr(vmIP); err != nil || !ip.Is4() || port < 1 || port > 65535 || sandboxID == "" {
		return SandboxRecord{}, fmt.Errorf("%w: invalid sandbox network parameters", ErrInvalidRequest)
	}

	state, err := s.readLocked()
	if err != nil {
		return SandboxRecord{}, err
	}

	if _, exists := s.committed[sandboxID]; exists {
		return SandboxRecord{}, fmt.Errorf("%w: %s", ErrDuplicateSandboxID, sandboxID)
	}
	for i := range state.Slots {
		if id := state.Slots[i].SandboxID; id != nil && *id == sandboxID {
			return SandboxRecord{}, fmt.Errorf("%w: %s", ErrDuplicateSandboxID, sandboxID)
		}
	}

	committedCPU, committedMem := s.committedTotalsLocked()
	availCPU := max(0, s.allocatableCPU-committedCPU)
	availMem := max(0, s.allocatableMem-committedMem)
	if reqCPUMilli > availCPU || reqMemBytes > availMem {
		return SandboxRecord{}, fmt.Errorf(
			"%w: requested cpu=%dm memory=%s, available cpu=%dm memory=%s (allocatable cpu=%dm memory=%s, committed cpu=%dm memory=%s)",
			ErrInsufficientResources,
			reqCPUMilli, resource.NewQuantity(reqMemBytes, resource.BinarySI).String(),
			availCPU, resource.NewQuantity(availMem, resource.BinarySI).String(),
			s.allocatableCPU, resource.NewQuantity(s.allocatableMem, resource.BinarySI).String(),
			committedCPU, resource.NewQuantity(committedMem, resource.BinarySI).String(),
		)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	for i := range state.Slots {
		slot := &state.Slots[i]
		if slot.SandboxID == nil && slot.Status == SlotStatusFree {
			ip, err := netip.ParseAddr(slot.VethIP)
			if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || slot.VethName == "" || slot.MAC == nil ||
				!filepath.IsLocal(slot.NetNS) || filepath.Base(slot.NetNS) != slot.NetNS || slot.NetNS == "." {
				return SandboxRecord{}, fmt.Errorf("invalid network configuration for slot %d", slot.Slot)
			}
			if mac, err := net.ParseMAC(*slot.MAC); err != nil || len(mac) != 6 {
				return SandboxRecord{}, fmt.Errorf("invalid MAC for slot %d", slot.Slot)
			}
			slot.SandboxID = &sandboxID
			slot.VMIP = &vmIP
			slot.VMPort = strconv.Itoa(port)
			slot.Status = SlotStatusCreating
			slot.CreatedAt = now
			slot.UpdatedAt = now
			slot.LastHeartbeat = ""

			if err := s.writeLocked(state); err != nil {
				return SandboxRecord{}, err
			}
			s.committed[sandboxID] = SandboxResource{
				CPUMilli:    reqCPUMilli,
				MemoryBytes: reqMemBytes,
			}
			return *slot, nil
		}
	}

	return SandboxRecord{}, ErrNoFreeTAPSlot
}

// MarkSlotReady publishes a running route only after the health check succeeds.
func (s *NetStateStore) MarkSlotReady(sandboxID string) (SandboxRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	state, err := s.readLocked()
	if err != nil {
		return SandboxRecord{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	for i := range state.Slots {
		slot := &state.Slots[i]
		if slot.SandboxID != nil && *slot.SandboxID == sandboxID {
			slot.Status = SlotStatusRunning
			slot.UpdatedAt = now
			slot.LastHeartbeat = now
			if err := s.writeLocked(state); err != nil {
				return SandboxRecord{}, err
			}
			return *slot, nil
		}
	}

	return SandboxRecord{}, fmt.Errorf("tap slot for sandbox %s not found", sandboxID)
}

// ReleaseSlot clears the allocation metadata and committed resource accounting for sandboxID
// so the TAP slot and quota can be reused. Returns true if a matching slot or ledger entry was released.
func (s *NetStateStore) ReleaseSlot(sandboxID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, inLedger := s.committed[sandboxID]

	state, err := s.readLocked()
	if err != nil {
		return inLedger, err
	}

	changed := false
	for i := range state.Slots {
		slot := &state.Slots[i]
		if slot.SandboxID != nil && *slot.SandboxID == sandboxID {
			slot.SandboxID = nil
			slot.VMIP = nil
			slot.VMPort = ""
			slot.Status = SlotStatusFree
			slot.CreatedAt = ""
			slot.UpdatedAt = ""
			slot.LastHeartbeat = ""
			changed = true
		}
	}
	if changed {
		if err := s.writeLocked(state); err != nil {
			return false, err
		}
	}
	delete(s.committed, sandboxID)
	return changed || inLedger, nil
}

func (s *NetStateStore) readLocked() (*NetState, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, fmt.Errorf("failed to read net state file %s: %w", s.path, err)
	}
	var state NetState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("failed to parse net state file %s: %w", s.path, err)
	}
	return &state, nil
}

// writeLocked atomically publishes a complete snapshot to the proxy's directory mount.
func (s *NetStateStore) writeLocked(state *NetState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal net state: %w", err)
	}
	data = append(data, '\n')
	f, err := os.CreateTemp(filepath.Dir(s.path), ".sandbox-net-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(0o664)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("failed to write net state file %s: %w", s.path, err)
	}
	return os.Rename(f.Name(), s.path)
}
