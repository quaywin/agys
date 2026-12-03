package profile

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// benchMcpSetup seeds a profile plus a shared registry with n servers and
// runs one merge so subsequent Apply calls measure the steady state (no
// changes → no writes).
func benchMcpSetup(b *testing.B, n int) string {
	b.Helper()
	tempHome := b.TempDir()
	b.Setenv("HOME", tempHome)
	b.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	dir, err := Create("bench")
	if err != nil {
		b.Fatalf("Create failed: %v", err)
	}
	for i := 0; i < n; i++ {
		entry := McpServerEntry{
			Name:    fmt.Sprintf("server-%02d", i),
			Command: "npx",
			Args:    []string{"-y", "some-mcp-server"},
			Env:     map[string]string{"KEY": "value"},
		}
		if i%3 == 0 {
			entry = McpServerEntry{Name: entry.Name, URL: "https://mcp.example.com/sse", Headers: map[string]string{"Authorization": "Bearer tok"}}
		}
		if err := AddSharedMcpServer(entry, false); err != nil {
			b.Fatalf("AddSharedMcpServer failed: %v", err)
		}
	}
	if err := ApplySharedMcpServers(dir); err != nil {
		b.Fatalf("initial apply failed: %v", err)
	}
	return dir
}

// BenchmarkApplySharedMcpServersSteadyState measures the per-launch merge cost
// when nothing changed — the hot path every `agys run` pays.
func BenchmarkApplySharedMcpServersSteadyState(b *testing.B) {
	for _, n := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("servers_%d", n), func(b *testing.B) {
			dir := benchMcpSetup(b, n)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := ApplySharedMcpServers(dir); err != nil {
					b.Fatalf("apply failed: %v", err)
				}
			}
		})
	}
}

// BenchmarkApplySharedMcpServersChanged measures the worst case: the registry
// changed, so the config is rewritten (fsync'd) every iteration.
func BenchmarkApplySharedMcpServersChanged(b *testing.B) {
	dir := benchMcpSetup(b, 8)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		entry := McpServerEntry{
			Name:    fmt.Sprintf("churn-%d", i),
			Command: "npx",
			Args:    []string{"-y", "x"},
		}
		if err := AddSharedMcpServer(entry, false); err != nil {
			b.Fatalf("AddSharedMcpServer failed: %v", err)
		}
		if err := ApplySharedMcpServers(dir); err != nil {
			b.Fatalf("apply failed: %v", err)
		}
	}
}

// BenchmarkReconcileSharedMcpServers isolates the pure ownership algorithm at
// 32 servers (in-memory, no I/O).
func BenchmarkReconcileSharedMcpServers(b *testing.B) {
	const n = 32
	shared := map[string]map[string]json.RawMessage{}
	for i := 0; i < n; i++ {
		shared[fmt.Sprintf("server-%02d", i)] = buildMcpServerFields(McpServerEntry{
			Name: "s", Command: "npx", Args: []string{"-y", "x"}, Env: map[string]string{"K": "v"},
		})
	}
	servers := map[string]map[string]json.RawMessage{}
	for k, v := range shared {
		servers[k] = v
	}
	injected := map[string]string{}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for k := range injected {
			delete(injected, k)
		}
		reconcileSharedMcpServers(servers, shared, injected)
	}
}

// BenchmarkNormalizeQuotaSummary measures the quota staleness pass on a
// two-bucket summary (the shape every cached profile carries).
func BenchmarkNormalizeQuotaSummary(b *testing.B) {
	summary := &QuotaSummary{Groups: []QuotaGroup{{
		Buckets: []QuotaBucket{
			{RemainingFraction: 0.5, ResetTime: time.Now().Add(time.Hour)},
			{RemainingFraction: 0.3, ResetTime: time.Now().Add(-time.Hour)},
		},
	}}}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		NormalizeQuotaSummary(summary)
	}
}
