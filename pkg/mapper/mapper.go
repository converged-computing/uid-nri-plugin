// Package mapper reads the available uid/gid range from /proc/self/uid_map
// and provides deterministic modulo mapping:
//
//	host_uid = base_uid + (container_uid % pool_size)
//
// This allows any container uid in 0-65535 to be served within a small
// HPC subuid allocation (e.g. 2048 slots). Collisions are accepted and
// logged as warnings — inter-container uid isolation is not a goal.
package mapper

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
)

// IDMapping is a single uid/gid map entry for the OCI spec.
type IDMapping struct {
	ContainerID uint32
	HostID      uint32
	Size        uint32
}

// Mapper provides deterministic uid/gid mapping from /proc/self/uid_map.
type Mapper struct {
	mu       sync.Mutex
	baseUID  uint32
	baseGID  uint32
	poolSize uint32
	// track seen mappings for collision warnings: slot -> first container uid seen
	seenUID map[uint32]uint32
	seenGID map[uint32]uint32
}

// New creates a Mapper by reading /proc/self/uid_map and /proc/self/gid_map.
func New() (*Mapper, error) {
	uidBase, uidSize, err := readFirstMap("/proc/self/uid_map")
	if err != nil {
		return nil, fmt.Errorf("reading uid_map: %w", err)
	}
	gidBase, _, err := readFirstMap("/proc/self/gid_map")
	if err != nil {
		return nil, fmt.Errorf("reading gid_map: %w", err)
	}

	log.Printf("[uid-nri] pool: base_uid=%d base_gid=%d pool_size=%d", uidBase, gidBase, uidSize)
	log.Printf("[uid-nri] mapping: container_uid → %d + (container_uid %% %d)", uidBase, uidSize)

	return &Mapper{
		baseUID:  uidBase,
		baseGID:  gidBase,
		poolSize: uidSize,
		seenUID:  make(map[uint32]uint32),
		seenGID:  make(map[uint32]uint32),
	}, nil
}

// BaseUID returns the host base uid.
func (m *Mapper) BaseUID() uint32 { return m.baseUID }

// PoolSize returns the number of available uid slots.
func (m *Mapper) PoolSize() uint32 { return m.poolSize }

// UIDMappings returns the full set of OCI LinuxIDMapping entries needed to
// cover container uids 0-65535 via modulo wrapping into the pool.
// Each block of pool_size container uids maps to the same host uid range.
func (m *Mapper) UIDMappings() []IDMapping {
	return m.buildMappings(m.baseUID)
}

// GIDMappings returns the equivalent mappings for gids.
func (m *Mapper) GIDMappings() []IDMapping {
	return m.buildMappings(m.baseGID)
}

// buildMappings generates contiguous block entries that cover 0-65535
// by repeating the same host range for each pool-sized block.
func (m *Mapper) buildMappings(base uint32) []IDMapping {
	var entries []IDMapping
	const maxID uint32 = 65536
	containerID := uint32(0)
	for containerID < maxID {
		size := m.poolSize
		if containerID+size > maxID {
			size = maxID - containerID
		}
		entries = append(entries, IDMapping{
			ContainerID: containerID,
			HostID:      base,
			Size:        size,
		})

		// Warn on first wrap (collision point)
		if containerID > 0 {
			m.mu.Lock()
			if _, seen := m.seenUID[base]; !seen {
				log.Printf("[uid-nri] WARNING: collision — container uids %d-%d map to same host range as uids 0-%d",
					containerID, containerID+size-1, m.poolSize-1)
				m.seenUID[base] = containerID
			}
			m.mu.Unlock()
		}

		containerID += m.poolSize
	}
	return entries
}

// readFirstMap reads /proc/self/uid_map or gid_map and returns the host base
// id and size from the first entry.
func readFirstMap(path string) (base, size uint32, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		// format: container_id  host_id  size
		hostID, err := strconv.ParseUint(fields[1], 10, 32)
		if err != nil {
			return 0, 0, fmt.Errorf("parsing host id in %s: %w", path, err)
		}
		sz, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil {
			return 0, 0, fmt.Errorf("parsing size in %s: %w", path, err)
		}
		return uint32(hostID), uint32(sz), nil
	}
	return 0, 0, fmt.Errorf("no entries found in %s", path)
}
