//go:build linux

package affinity

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Measure reads the live CPU affinity and NUMA memory distribution of pid and its
// descendant processes from procfs.
func Measure(pid int) Observed {
	if pid <= 0 {
		return Observed{}
	}
	pids := []int{pid}
	for p := range proc.Owners([]int{pid}) {
		if p != pid {
			pids = append(pids, p)
		}
	}
	slices.Sort(pids)
	return measureFrom("/proc", pid, pids)
}

func measureFrom(procRoot string, rootPID int, pids []int) Observed {
	var obs Observed
	if data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(rootPID), "status")); err == nil {
		obs.CPUs = parseStatusField(string(data), "Cpus_allowed_list")
	}

	type totals struct {
		bytes     uint64
		anonBytes uint64
		fileBytes uint64
	}
	byNode := map[uint32]*totals{}
	var policies []string
	seenPolicy := map[string]bool{}
	readAny := false
	pageFallback := uint64(os.Getpagesize())

	for _, pid := range pids {
		data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "numa_maps"))
		if err != nil {
			continue
		}
		readAny = true
		parsedPolicies, entries := parseNumaMaps(string(data), pageFallback)
		for _, pol := range parsedPolicies {
			if !seenPolicy[pol] {
				seenPolicy[pol] = true
				policies = append(policies, pol)
			}
		}
		for _, e := range entries {
			t := byNode[e.node]
			if t == nil {
				t = &totals{}
				byNode[e.node] = t
			}
			t.bytes += e.bytes
			t.anonBytes += e.anonBytes
			t.fileBytes += e.fileBytes
		}
	}

	if !readAny {
		obs.Warnings = append(obs.Warnings, fmt.Sprintf("could not read /proc/%d/numa_maps", rootPID))
		return obs
	}

	obs.MemoryPolicy = summarizeObservedPolicies(policies)
	nodes := make([]uint32, 0, len(byNode))
	for id := range byNode {
		nodes = append(nodes, id)
	}
	slices.Sort(nodes)
	for _, id := range nodes {
		t := byNode[id]
		obs.MemoryNodes = append(obs.MemoryNodes, &v1.NumaMemory{
			Node:      id,
			Bytes:     t.bytes,
			AnonBytes: t.anonBytes,
			FileBytes: t.fileBytes,
		})
	}
	return obs
}

type nodeMapEntry struct {
	node      uint32
	bytes     uint64
	anonBytes uint64
	fileBytes uint64
}

// parseNumaMaps parses /proc/<pid>/numa_maps lines into active policies and per-node byte counts.
func parseNumaMaps(text string, defaultPageSize uint64) (policies []string, entries []nodeMapEntry) {
	if defaultPageSize == 0 {
		defaultPageSize = 4096
	}
	seenPolicy := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		policy, idx := parsePolicyToken(fields[1:])
		if policy != "" && !seenPolicy[policy] {
			seenPolicy[policy] = true
			policies = append(policies, policy)
		}

		pageSize := defaultPageSize
		var hasFile bool
		var anonPages uint64
		var nodePages []struct {
			node  uint32
			pages uint64
		}
		var totalNodePages uint64

		for _, tok := range fields[1+idx:] {
			switch {
			case strings.HasPrefix(tok, "file="):
				hasFile = true
			case strings.HasPrefix(tok, "anon="):
				if n, err := strconv.ParseUint(tok[len("anon="):], 10, 64); err == nil {
					anonPages = n
				}
			case strings.HasPrefix(tok, "kernelpagesize_kB="):
				if kb, err := strconv.ParseUint(tok[len("kernelpagesize_kB="):], 10, 64); err == nil && kb > 0 {
					pageSize = kb << 10
				}
			case len(tok) >= 4 && tok[0] == 'N':
				eq := strings.IndexByte(tok, '=')
				if eq <= 1 {
					continue
				}
				nodeID, err1 := strconv.ParseUint(tok[1:eq], 10, 32)
				pages, err2 := strconv.ParseUint(tok[eq+1:], 10, 64)
				if err1 != nil || err2 != nil || pages == 0 {
					continue
				}
				nodePages = append(nodePages, struct {
					node  uint32
					pages uint64
				}{node: uint32(nodeID), pages: pages})
				totalNodePages += pages
			}
		}

		if totalNodePages == 0 {
			continue
		}
		for _, np := range nodePages {
			total := np.pages * pageSize
			var anon, file uint64
			switch {
			case !hasFile:
				anon = total
			case anonPages == 0:
				file = total
			case anonPages >= totalNodePages:
				anon = total
			default:
				ratio := float64(anonPages) / float64(totalNodePages)
				anon = uint64(math.Round(float64(total) * ratio))
				if anon > total {
					anon = total
				}
				file = total - anon
			}
			entries = append(entries, nodeMapEntry{
				node:      np.node,
				bytes:     total,
				anonBytes: anon,
				fileBytes: file,
			})
		}
	}
	return policies, entries
}

// parsePolicyToken extracts the mempolicy field from tokens after the VMA address,
// handling Linux 5.15+'s two-token "prefer (many):<nodes>" format.
func parsePolicyToken(tokens []string) (policy string, consumed int) {
	if len(tokens) == 0 {
		return "", 0
	}
	if tokens[0] == "prefer" && len(tokens) > 1 && strings.HasPrefix(tokens[1], "(many)") {
		return tokens[0] + " " + tokens[1], 2
	}
	return tokens[0], 1
}

// summarizeObservedPolicies returns non-default policies when present, or "default" when all VMAs use it.
func summarizeObservedPolicies(policies []string) string {
	var nonDefault []string
	hasDefault := false
	for _, p := range policies {
		if p == "default" {
			hasDefault = true
			continue
		}
		nonDefault = append(nonDefault, p)
	}
	if len(nonDefault) > 0 {
		slices.Sort(nonDefault)
		return strings.Join(slices.Compact(nonDefault), ", ")
	}
	if hasDefault {
		return "default"
	}
	return ""
}

func parseStatusField(status, name string) string {
	for _, line := range strings.Split(status, "\n") {
		key, val, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(key) == name {
			return strings.TrimSpace(val)
		}
	}
	return ""
}
