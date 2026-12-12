package acpproxy

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

const (
	initCacheFileName   = "acp_init_cache.json"
	initCacheMaxAge     = 7 * 24 * time.Hour
	initCacheMaxEntries = 8
)

// InitResultCache caches static ACP initialize responses across proxy invocations.
type InitResultCache interface {
	Load(key string) (json.RawMessage, bool)
	Save(key string, result json.RawMessage)
}

type initCacheEntry struct {
	Result   json.RawMessage `json:"result"`
	CachedAt time.Time       `json:"cachedAt"`
}

type initCacheFile struct {
	Entries map[string]initCacheEntry `json:"entries"`
}

// DiskInitResultCache stores ACP initialize responses in ~/.agys/acp_init_cache.json.
type DiskInitResultCache struct {
	mu       sync.Mutex
	filePath string
	nowFn    func() time.Time
}

// NewDiskInitResultCache returns a DiskInitResultCache stored under ~/.agys (or $AGYS_DIR).
func NewDiskInitResultCache() *DiskInitResultCache {
	path := ""
	if agysDir, err := profile.GetAgysDir(); err == nil && agysDir != "" {
		path = filepath.Join(agysDir, initCacheFileName)
	}
	return NewDiskInitResultCacheAt(path)
}

// NewDiskInitResultCacheAt returns a DiskInitResultCache backed by a specific file path.
func NewDiskInitResultCacheAt(path string) *DiskInitResultCache {
	return &DiskInitResultCache{
		filePath: path,
		nowFn:    time.Now,
	}
}

func (c *DiskInitResultCache) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

// Load returns a cached initialize result for key if present, valid JSON, and unexpired.
func (c *DiskInitResultCache) Load(key string) (json.RawMessage, bool) {
	if c == nil || c.filePath == "" || key == "" {
		return nil, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	data, err := os.ReadFile(c.filePath)
	if err != nil {
		return nil, false
	}

	var doc initCacheFile
	if err := json.Unmarshal(data, &doc); err != nil || doc.Entries == nil {
		return nil, false
	}

	entry, ok := doc.Entries[key]
	if !ok || len(entry.Result) == 0 || !json.Valid(entry.Result) {
		return nil, false
	}
	if entry.CachedAt.IsZero() || c.now().Sub(entry.CachedAt) > initCacheMaxAge {
		return nil, false
	}

	return append(json.RawMessage(nil), entry.Result...), true
}

// Save stores a cached initialize result for key using atomic file replacement.
func (c *DiskInitResultCache) Save(key string, result json.RawMessage) {
	if c == nil || c.filePath == "" || key == "" || len(result) == 0 || !json.Valid(result) {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	doc := initCacheFile{
		Entries: make(map[string]initCacheEntry),
	}
	if data, err := os.ReadFile(c.filePath); err == nil {
		var existing initCacheFile
		if json.Unmarshal(data, &existing) == nil && existing.Entries != nil {
			for k, v := range existing.Entries {
				if !v.CachedAt.IsZero() && now.Sub(v.CachedAt) <= initCacheMaxAge && len(v.Result) > 0 && json.Valid(v.Result) {
					doc.Entries[k] = v
				}
			}
		}
	}

	doc.Entries[key] = initCacheEntry{
		Result:   append(json.RawMessage(nil), result...),
		CachedAt: now,
	}

	// Keep the cache file compact by evicting the oldest entries if it grows too large.
	for len(doc.Entries) > initCacheMaxEntries {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range doc.Entries {
			if k == key {
				continue
			}
			if oldestKey == "" || v.CachedAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.CachedAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(doc.Entries, oldestKey)
	}

	encoded, err := json.Marshal(doc)
	if err != nil {
		return
	}

	dir := filepath.Dir(c.filePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".acp_init_cache_*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, c.filePath); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func buildInitCacheKey(passThroughArgs []string, initParams json.RawMessage) string {
	agyPath, err := exec.LookPath("agy")
	if err != nil || agyPath == "" {
		return ""
	}
	realPath, err := filepath.EvalSymlinks(agyPath)
	if err != nil || realPath == "" {
		realPath = agyPath
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return ""
	}

	var protoRaw string
	if m, mErr := decodeObjectMap(initParams); mErr == nil {
		if pv, ok := m["protocolVersion"]; ok {
			protoRaw = strings.TrimSpace(string(pv))
		}
	}

	argsJSON, _ := json.Marshal(passThroughArgs)
	return fmt.Sprintf("agy=%s|size=%d|mtime=%d|proto=%s|args=%s",
		realPath, info.Size(), info.ModTime().UnixNano(), protoRaw, string(argsJSON))
}
