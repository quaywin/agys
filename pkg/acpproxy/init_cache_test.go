package acpproxy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDiskInitResultCache_RoundTripAndKeyInvalidation(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "acp_init_cache.json")

	now := time.Unix(1700000000, 0)
	cache := NewDiskInitResultCacheAt(cachePath)
	cache.nowFn = func() time.Time { return now }

	if _, ok := cache.Load("k1"); ok {
		t.Fatalf("expected cache miss on non-existent file")
	}

	payload := json.RawMessage(`{"protocolVersion":1,"agentInfo":{"name":"test"}}`)
	cache.Save("k1", payload)

	got, ok := cache.Load("k1")
	if !ok {
		t.Fatalf("expected cache hit for k1")
	}
	if string(got) != string(payload) {
		t.Fatalf("unexpected cached payload: got %s, want %s", string(got), string(payload))
	}

	if _, ok := cache.Load("k2"); ok {
		t.Fatalf("expected cache miss for mismatched key k2")
	}

	// Verify 0600 permissions.
	info, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("stat cache file: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Errorf("expected 0600 perms, got %o", mode)
	}

	// Expired entry must miss.
	now = now.Add(initCacheMaxAge + time.Second)
	if _, ok := cache.Load("k1"); ok {
		t.Fatalf("expected cache miss after expiry")
	}

	// Corrupt JSON must miss cleanly without error/panic, and Save recovers.
	if err := os.WriteFile(cachePath, []byte("{corrupt"), 0600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if _, ok := cache.Load("k1"); ok {
		t.Fatalf("expected cache miss on corrupt JSON")
	}
	cache.Save("k1", payload)
	if got, ok := cache.Load("k1"); !ok || string(got) != string(payload) {
		t.Fatalf("expected cache recovery after Save, got ok=%v payload=%s", ok, string(got))
	}
}

func TestBuildInitCacheKey_ChangesOnBinaryOrArgsOrProto(t *testing.T) {
	binDir := t.TempDir()
	agyBin := filepath.Join(binDir, "agy")
	if err := os.WriteFile(agyBin, []byte("#!/bin/sh\necho ok\n"), 0755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}
	t.Setenv("PATH", binDir)

	k1 := buildInitCacheKey(nil, json.RawMessage(`{"protocolVersion":1}`))
	if k1 == "" {
		t.Fatalf("expected non-empty cache key when agy is on PATH")
	}

	kDiffArgs := buildInitCacheKey([]string{"--sandbox"}, json.RawMessage(`{"protocolVersion":1}`))
	if kDiffArgs == k1 {
		t.Errorf("expected key to change when passThroughArgs change")
	}

	kDiffProto := buildInitCacheKey(nil, json.RawMessage(`{"protocolVersion":2}`))
	if kDiffProto == k1 {
		t.Errorf("expected key to change when protocolVersion changes")
	}

	// Changing binary size/contents must invalidate the cache key.
	if err := os.WriteFile(agyBin, []byte("#!/bin/sh\necho updated-binary\n"), 0755); err != nil {
		t.Fatalf("update fake agy: %v", err)
	}
	kDiffBin := buildInitCacheKey(nil, json.RawMessage(`{"protocolVersion":1}`))
	if kDiffBin == k1 {
		t.Errorf("expected key to change when agy binary changes")
	}
}
