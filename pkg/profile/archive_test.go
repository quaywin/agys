package profile

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExportImport(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	srcName := "exp-profile"
	dstName := "imp-profile"

	// Create source profile
	srcDir, err := Create(srcName)
	if err != nil {
		t.Fatalf("Create error: %v", err)
	}

	// Add files and directories inside source profile
	subDir := filepath.Join(srcDir, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(subDir, 0700); err != nil {
		t.Fatalf("Failed to create subdir: %v", err)
	}
	testFilePath := filepath.Join(subDir, "oauth-token")
	testContent := `{"token": {"access_token": "foo"}}`
	if err := os.WriteFile(testFilePath, []byte(testContent), 0600); err != nil {
		t.Fatalf("Failed to write file: %v", err)
	}

	// Export to buffer
	var buf bytes.Buffer
	if err := ExportProfile(srcName, &buf); err != nil {
		t.Fatalf("Export error: %v", err)
	}

	// Import under new name from buffer
	if err := ImportProfile(&buf, dstName, false); err != nil {
		t.Fatalf("Import error: %v", err)
	}

	// Verify imported profile exists and contains matching contents
	dstExists, dstDir, err := Exists(dstName)
	if err != nil {
		t.Fatalf("Exists dest error: %v", err)
	}
	if !dstExists {
		t.Fatalf("Expected imported profile to exist")
	}

	importedFilePath := filepath.Join(dstDir, ".gemini", "antigravity-cli", "oauth-token")
	data, err := os.ReadFile(importedFilePath)
	if err != nil {
		t.Fatalf("Failed to read imported file: %v", err)
	}
	if string(data) != testContent {
		t.Errorf("Expected content %q, got %q", testContent, string(data))
	}

	// Test overwrite fails if false
	var buf2 bytes.Buffer
	_ = ExportProfile(srcName, &buf2)
	err = ImportProfile(&buf2, dstName, false)
	if err == nil {
		t.Errorf("Expected import to fail on existing profile when overwrite=false")
	}

	// Test overwrite succeeds if true
	var buf3 bytes.Buffer
	_ = ExportProfile(srcName, &buf3)
	err = ImportProfile(&buf3, dstName, true)
	if err != nil {
		t.Errorf("Expected import to succeed on existing profile when overwrite=true: %v", err)
	}
}

func TestExportImportAll(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	// Create two profiles
	p1Name := "profile-one"
	p2Name := "profile-two"
	dir1, _ := Create(p1Name)
	dir2, _ := Create(p2Name)

	_ = os.WriteFile(filepath.Join(dir1, "data1.txt"), []byte("content1"), 0600)
	_ = os.WriteFile(filepath.Join(dir2, "data2.txt"), []byte("content2"), 0600)

	// Export all
	var buf bytes.Buffer
	if err := ExportAll(&buf); err != nil {
		t.Fatalf("ExportAll error: %v", err)
	}

	// Clear profile-one and profile-two to test restoration
	_ = Delete(p1Name)
	_ = Delete(p2Name)

	// Import all
	if err := ImportAll(&buf, false); err != nil {
		t.Fatalf("ImportAll error: %v", err)
	}

	// Verify both profiles restored
	e1, d1, _ := Exists(p1Name)
	e2, d2, _ := Exists(p2Name)
	if !e1 || !e2 {
		t.Fatalf("Expected both profiles to be imported")
	}

	content1, _ := os.ReadFile(filepath.Join(d1, "data1.txt"))
	content2, _ := os.ReadFile(filepath.Join(d2, "data2.txt"))
	if string(content1) != "content1" || string(content2) != "content2" {
		t.Errorf("Restored contents do not match")
	}
}

func TestImportDirectoryTraversalProtection(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	dstName := "safe-profile"

	// Build a malicious in-memory tar archive trying to escape to "../../malicious.txt"
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	header := &tar.Header{
		Name:     "safe-profile/../../../malicious.txt",
		Mode:     0600,
		Size:     12,
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(header); err != nil {
		t.Fatalf("Failed to write header: %v", err)
	}
	if _, err := tw.Write([]byte("evil content")); err != nil {
		t.Fatalf("Failed to write body: %v", err)
	}

	tw.Close()
	gw.Close()

	// Import should fail with a directory traversal error
	err := ImportProfile(&buf, dstName, false)
	if err == nil {
		t.Fatalf("Expected directory traversal check to block import, but it succeeded")
	}
	t.Logf("Blocked malicious import as expected: %v", err)
}

func TestExportExcludesCacheAndBloat(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profName := "bloat-profile"
	dir, err := Create(profName)
	if err != nil {
		t.Fatalf("Create error: %v", err)
	}

	// Create valid profile file
	_ = os.MkdirAll(filepath.Join(dir, ".gemini", "antigravity-cli"), 0700)
	_ = os.WriteFile(filepath.Join(dir, ".gemini", "antigravity-cli", "settings.json"), []byte(`{}`), 0600)

	// Create bloat dirs that must be excluded
	_ = os.MkdirAll(filepath.Join(dir, ".cache", "huge"), 0700)
	_ = os.WriteFile(filepath.Join(dir, ".cache", "huge", "temp.bin"), []byte("junk"), 0600)

	_ = os.MkdirAll(filepath.Join(dir, ".npm", "_cacache"), 0700)
	_ = os.WriteFile(filepath.Join(dir, ".npm", "_cacache", "cache.dat"), []byte("junk"), 0600)

	_ = os.MkdirAll(filepath.Join(dir, "Library", "Caches", "Chromium"), 0700)
	_ = os.WriteFile(filepath.Join(dir, "Library", "Caches", "Chromium", "data"), []byte("junk"), 0600)

	_ = os.MkdirAll(filepath.Join(dir, ".config", "colima", "_lima"), 0700)
	_ = os.WriteFile(filepath.Join(dir, ".config", "colima", "_lima", "disk.img"), []byte("huge-vm-disk"), 0600)

	_ = os.MkdirAll(filepath.Join(dir, "ide-data", "CachedData"), 0700)
	_ = os.WriteFile(filepath.Join(dir, "ide-data", "CachedData", "code.js"), []byte("junk"), 0600)

	var buf bytes.Buffer
	if err := ExportProfile(profName, &buf); err != nil {
		t.Fatalf("ExportProfile failed: %v", err)
	}

	// Read back archive entries
	gr, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatalf("gzip reader failed: %v", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	foundSettings := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar read error: %v", err)
		}

		if strings.Contains(hdr.Name, ".cache") ||
			strings.Contains(hdr.Name, ".npm") ||
			strings.Contains(hdr.Name, "Library/Caches") ||
			strings.Contains(hdr.Name, "colima") ||
			strings.Contains(hdr.Name, "CachedData") {
			t.Errorf("Archive contains excluded entry: %s", hdr.Name)
		}

		if strings.Contains(hdr.Name, "settings.json") {
			foundSettings = true
		}
	}

	if !foundSettings {
		t.Errorf("Expected settings.json to be included in archive")
	}
}

func TestExportProfile_GitConfigExclusion(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profName := "gitconfig-prof"
	dir, err := Create(profName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// 1. Symlinked .gitconfig should be skipped
	hostGitConfig := filepath.Join(tempHome, ".gitconfig")
	_ = os.WriteFile(hostGitConfig, []byte("[user]\nname=Host\n"), 0644)
	profGitConfig := filepath.Join(dir, ".gitconfig")
	_ = os.Remove(profGitConfig)
	if err := os.Symlink(hostGitConfig, profGitConfig); err == nil {
		var buf bytes.Buffer
		if err := ExportProfile(profName, &buf); err != nil {
			t.Fatalf("ExportProfile failed: %v", err)
		}

		gr, err := gzip.NewReader(&buf)
		if err != nil {
			t.Fatalf("gzip reader failed: %v", err)
		}
		defer gr.Close()
		tr := tar.NewReader(gr)
		foundGitConfig := false
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("tar read error: %v", err)
			}
			if strings.HasSuffix(hdr.Name, ".gitconfig") {
				foundGitConfig = true
				break
			}
		}
		if foundGitConfig {
			t.Errorf("expected symlinked .gitconfig to be excluded from profile archive")
		}
	}

	// 2. Regular (isolated) .gitconfig should be included
	_ = os.Remove(profGitConfig)
	_ = os.WriteFile(profGitConfig, []byte("[user]\nname=Isolated\n"), 0644)
	var buf2 bytes.Buffer
	if err := ExportProfile(profName, &buf2); err != nil {
		t.Fatalf("ExportProfile failed: %v", err)
	}
	gr2, err := gzip.NewReader(&buf2)
	if err != nil {
		t.Fatalf("gzip reader failed: %v", err)
	}
	defer gr2.Close()
	tr2 := tar.NewReader(gr2)
	foundIsolatedGitConfig := false
	for {
		hdr, err := tr2.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar read error: %v", err)
		}
		if strings.HasSuffix(hdr.Name, ".gitconfig") {
			foundIsolatedGitConfig = true
			break
		}
	}
	if !foundIsolatedGitConfig {
		t.Errorf("expected regular (isolated) .gitconfig to be included in profile archive")
	}
}

func buildTestTarGz(t *testing.T, entries []struct {
	name     string
	typeflag byte
	body     string
	linkname string
	mode     int64
}) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			if e.typeflag == tar.TypeDir {
				mode = 0700
			} else {
				mode = 0600
			}
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Mode:     mode,
			Size:     int64(len(e.body)),
			Linkname: e.linkname,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader(%s) failed: %v", e.name, err)
		}
		if e.typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("Write(%s) failed: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close failed: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip Close failed: %v", err)
	}
	return &buf
}

func TestImportAgysState(t *testing.T) {
	tempHome := t.TempDir()
	agysDir := filepath.Join(tempHome, ".agys")
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", agysDir)

	entries := []struct {
		name     string
		typeflag byte
		body     string
		linkname string
		mode     int64
	}{
		{name: "profiles/", typeflag: tar.TypeDir},
		{name: "profiles/work/", typeflag: tar.TypeDir},
		{name: "profiles/work/.gemini/antigravity-cli/settings.json", typeflag: tar.TypeReg, body: `{"model":"gemini-4"}`},
		{name: "profiles/work/.gemini/antigravity-cli/conversations/c1.pb", typeflag: tar.TypeReg, body: "hist"},
		{name: "profiles/work/.gemini/antigravity-cli/brain/b1/note.md", typeflag: tar.TypeReg, body: "brain"},
		{name: "profiles/work/custom-tools/brain/guide.md", typeflag: tar.TypeReg, body: "tool-brain"},
		{name: "profiles/work/Cargo.lock", typeflag: tar.TypeReg, body: "cargo-lock"},
		{name: "profiles/work/.cache/junk.bin", typeflag: tar.TypeReg, body: "cache"},
		{name: "profiles/work/.agys.lock", typeflag: tar.TypeReg, body: ""},
		{name: "profiles/work/._settings.json", typeflag: tar.TypeReg, body: "appledouble"},
		{name: "profiles/work/.gitconfig", typeflag: tar.TypeSymlink, linkname: "/Users/remote/.gitconfig"},
		{name: "profiles/work/.agents/skills", typeflag: tar.TypeSymlink, linkname: "/Users/remote/.agents/skills"},
		{name: "mcp_shared.json", typeflag: tar.TypeReg, body: `{"mcpServers":{"ctx7":{}}}`},
		{name: "priorities.json", typeflag: tar.TypeReg, body: `{"work":10}`},
		{name: "disabled.json", typeflag: tar.TypeReg, body: `{"old":true}`},
		{name: "current", typeflag: tar.TypeReg, body: "work\n"},
		{name: "evil_unlisted.txt", typeflag: tar.TypeReg, body: "ignore-me"},
	}

	// Test with NoHistory: true
	res, err := ImportAgysState(buildTestTarGz(t, entries), AgysImportOptions{Overwrite: false, NoHistory: true})
	if err != nil {
		t.Fatalf("ImportAgysState failed: %v", err)
	}
	if len(res.Profiles) != 1 || res.Profiles[0] != "work" {
		t.Fatalf("expected [work] profile imported, got %v", res.Profiles)
	}
	if len(res.GlobalFiles) != 4 {
		t.Fatalf("expected 4 global files imported, got %v", res.GlobalFiles)
	}

	workDir := filepath.Join(agysDir, "profiles", "work")
	if data, err := os.ReadFile(filepath.Join(workDir, ".gemini", "antigravity-cli", "settings.json")); err != nil || string(data) != `{"model":"gemini-4"}` {
		t.Fatalf("settings.json mismatch: %v %q", err, string(data))
	}
	if _, err := os.Stat(filepath.Join(workDir, "custom-tools", "brain", "guide.md")); err != nil {
		t.Errorf("expected non-history brain file under custom-tools to be preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "Cargo.lock")); err != nil {
		t.Errorf("expected non-agys Cargo.lock file to be preserved: %v", err)
	}
	for _, shouldNotExist := range []string{
		filepath.Join(workDir, ".gemini", "antigravity-cli", "conversations", "c1.pb"),
		filepath.Join(workDir, ".gemini", "antigravity-cli", "brain", "b1", "note.md"),
		filepath.Join(workDir, ".cache", "junk.bin"),
		filepath.Join(workDir, ".agys.lock"),
		filepath.Join(workDir, "._settings.json"),
		filepath.Join(workDir, ".gitconfig"),
		filepath.Join(workDir, ".agents", "skills"),
		filepath.Join(agysDir, "evil_unlisted.txt"),
	} {
		if _, err := os.Lstat(shouldNotExist); !os.IsNotExist(err) {
			t.Errorf("expected %s to be skipped, but it exists", shouldNotExist)
		}
	}

	if data, err := os.ReadFile(filepath.Join(agysDir, "mcp_shared.json")); err != nil || !strings.Contains(string(data), "ctx7") {
		t.Errorf("expected mcp_shared.json restored, got err=%v data=%q", err, string(data))
	}

	// Overwrite=false should fail when profile already exists
	if _, err := ImportAgysState(buildTestTarGz(t, entries), AgysImportOptions{Overwrite: false}); err == nil {
		t.Errorf("expected ImportAgysState with Overwrite=false to fail on existing profile")
	}

	// Overwrite=true and NoHistory=false should restore conversations and brain
	if _, err := ImportAgysState(buildTestTarGz(t, entries), AgysImportOptions{Overwrite: true, NoHistory: false}); err != nil {
		t.Fatalf("ImportAgysState overwrite failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, ".gemini", "antigravity-cli", "conversations", "c1.pb")); err != nil {
		t.Errorf("expected conversation file restored when NoHistory=false: %v", err)
	}
}

func TestImportAgysState_MirrorPruning(t *testing.T) {
	tempHome := t.TempDir()
	agysDir := filepath.Join(tempHome, ".agys")
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", agysDir)

	if _, err := Create("stale-prof"); err != nil {
		t.Fatalf("Create stale-prof failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agysDir, "mcp_shared.json"), []byte(`{"mcpServers":{"old":{}}}`), 0600); err != nil {
		t.Fatalf("write mcp_shared.json failed: %v", err)
	}

	entries := []struct {
		name     string
		typeflag byte
		body     string
		linkname string
		mode     int64
	}{
		{name: "profiles/", typeflag: tar.TypeDir},
		{name: "profiles/remote-only/", typeflag: tar.TypeDir},
		{name: "profiles/remote-only/.gemini/antigravity-cli/settings.json", typeflag: tar.TypeReg, body: `{}`},
		{name: "current", typeflag: tar.TypeReg, body: "remote-only\n"},
	}

	// Mirror without Overwrite must fail
	if _, err := ImportAgysState(buildTestTarGz(t, entries), AgysImportOptions{Overwrite: false, Mirror: true}); err == nil {
		t.Fatalf("expected mirror without Overwrite to fail")
	}

	// Mirror with an empty profile list must refuse to wipe local profiles
	emptyEntries := []struct {
		name     string
		typeflag byte
		body     string
		linkname string
		mode     int64
	}{
		{name: "current", typeflag: tar.TypeReg, body: "stale-prof\n"},
	}
	if _, err := ImportAgysState(buildTestTarGz(t, emptyEntries), AgysImportOptions{Overwrite: true, Mirror: true}); err == nil {
		t.Fatalf("expected mirror with zero imported profiles to fail safely")
	}
	if exists, _, _ := Exists("stale-prof"); !exists {
		t.Fatalf("expected stale-prof to remain untouched after refused empty mirror")
	}

	res, err := ImportAgysState(buildTestTarGz(t, entries), AgysImportOptions{Overwrite: true, Mirror: true})
	if err != nil {
		t.Fatalf("ImportAgysState mirror failed: %v", err)
	}

	if len(res.PrunedProfiles) != 1 || res.PrunedProfiles[0] != "stale-prof" {
		t.Errorf("expected PrunedProfiles=[stale-prof], got %v", res.PrunedProfiles)
	}
	if len(res.PrunedGlobalFiles) != 1 || res.PrunedGlobalFiles[0] != "mcp_shared.json" {
		t.Errorf("expected PrunedGlobalFiles=[mcp_shared.json], got %v", res.PrunedGlobalFiles)
	}
	if exists, _, _ := Exists("stale-prof"); exists {
		t.Errorf("expected stale-prof directory to be removed in mirror mode")
	}
	if _, err := os.Stat(filepath.Join(agysDir, "mcp_shared.json")); !os.IsNotExist(err) {
		t.Errorf("expected stale mcp_shared.json to be removed in mirror mode")
	}
}

func TestImportAgysState_DirectoryTraversal(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	entries := []struct {
		name     string
		typeflag byte
		body     string
		linkname string
		mode     int64
	}{
		{name: "profiles/work/../../escaped.txt", typeflag: tar.TypeReg, body: "pwn"},
	}

	if _, err := ImportAgysState(buildTestTarGz(t, entries), AgysImportOptions{Overwrite: true}); err == nil {
		t.Fatalf("expected directory traversal to be rejected")
	}
}

func TestExportImport_SharedHistoryPortableAndDeduplicated(t *testing.T) {
	srcHome := t.TempDir()
	srcAgys := filepath.Join(srcHome, ".agys")
	t.Setenv("HOME", srcHome)
	t.Setenv("AGYS_REAL_HOME", srcHome)
	t.Setenv("AGYS_DIR", srcAgys)

	pDir, err := Create("work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Create("personal"); err != nil {
		t.Fatal(err)
	}
	convPath := filepath.Join(pDir, ".gemini", "antigravity-cli", "conversations", "c1.db")
	if err := os.WriteFile(convPath, []byte("shared-conv-payload"), 0600); err != nil {
		t.Fatal(err)
	}

	// 1. Single-profile export dereferences shared symlinks so backup is portable.
	var singleBuf bytes.Buffer
	if err := ExportProfile("work", &singleBuf); err != nil {
		t.Fatalf("ExportProfile failed: %v", err)
	}
	// 2. ExportAll archives shared/antigravity-cli once without remote absolute symlinks.
	var allBuf bytes.Buffer
	if err := ExportAll(&allBuf); err != nil {
		t.Fatalf("ExportAll failed: %v", err)
	}

	// Restore into a completely fresh AGYS_DIR.
	dstHome := t.TempDir()
	dstAgys := filepath.Join(dstHome, ".agys")
	t.Setenv("HOME", dstHome)
	t.Setenv("AGYS_REAL_HOME", dstHome)
	t.Setenv("AGYS_DIR", dstAgys)

	if err := ImportProfile(bytes.NewReader(singleBuf.Bytes()), "restored", false); err != nil {
		t.Fatalf("ImportProfile failed: %v", err)
	}
	restoredDB := filepath.Join(dstAgys, "profiles", "restored", ".gemini", "antigravity-cli", "conversations", "c1.db")
	if data, err := os.ReadFile(restoredDB); err != nil || string(data) != "shared-conv-payload" {
		t.Fatalf("expected dereferenced conversation in single export/import, got %q (err=%v)", string(data), err)
	}

	// Fresh target for ImportAll.
	dstHome2 := t.TempDir()
	dstAgys2 := filepath.Join(dstHome2, ".agys")
	t.Setenv("HOME", dstHome2)
	t.Setenv("AGYS_REAL_HOME", dstHome2)
	t.Setenv("AGYS_DIR", dstAgys2)

	if err := ImportAll(bytes.NewReader(allBuf.Bytes()), false); err != nil {
		t.Fatalf("ImportAll failed: %v", err)
	}
	sharedDB := filepath.Join(dstAgys2, "shared", "antigravity-cli", "conversations", "c1.db")
	if data, err := os.ReadFile(sharedDB); err != nil || string(data) != "shared-conv-payload" {
		t.Fatalf("expected shared conversation restored by ImportAll, got %q (err=%v)", string(data), err)
	}
	// Remote absolute symlinks must NOT be baked into restored profiles.
	if _, lerr := os.Lstat(filepath.Join(dstAgys2, "profiles", "work", ".gemini", "antigravity-cli", "conversations")); !os.IsNotExist(lerr) {
		t.Fatalf("expected remote host symlink not to be imported verbatim, err=%v", lerr)
	}

	// 3. ImportAgysState respects NoHistory when archive contains shared/antigravity-cli.
	dstHome3 := t.TempDir()
	dstAgys3 := filepath.Join(dstHome3, ".agys")
	t.Setenv("HOME", dstHome3)
	t.Setenv("AGYS_REAL_HOME", dstHome3)
	t.Setenv("AGYS_DIR", dstAgys3)

	sharedEntries := []struct {
		name     string
		typeflag byte
		body     string
		linkname string
		mode     int64
	}{
		{name: "profiles/work/.gemini/antigravity-cli/settings.json", typeflag: tar.TypeReg, body: `{}`},
		{name: "profiles/work/.gemini/antigravity-cli/conversations", typeflag: tar.TypeSymlink, linkname: "/remote/.agys/shared/antigravity-cli/conversations"},
		{name: "shared/antigravity-cli/conversations/s1.db", typeflag: tar.TypeReg, body: "shared-ssh"},
	}
	if _, err := ImportAgysState(buildTestTarGz(t, sharedEntries), AgysImportOptions{Overwrite: false, NoHistory: true}); err != nil {
		t.Fatalf("ImportAgysState no-history failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstAgys3, "shared", "antigravity-cli", "conversations", "s1.db")); !os.IsNotExist(err) {
		t.Fatalf("expected shared history skipped with NoHistory=true, err=%v", err)
	}
	if _, err := ImportAgysState(buildTestTarGz(t, sharedEntries), AgysImportOptions{Overwrite: true, NoHistory: false}); err != nil {
		t.Fatalf("ImportAgysState full failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dstAgys3, "shared", "antigravity-cli", "conversations", "s1.db")); err != nil || string(data) != "shared-ssh" {
		t.Fatalf("expected shared history restored with NoHistory=false, got %q (err=%v)", string(data), err)
	}
}

