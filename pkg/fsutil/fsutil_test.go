package fsutil

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFileAtomic_SuccessAndOverwrite(t *testing.T) {
	tempDir := t.TempDir()
	targetFile := filepath.Join(tempDir, "sub", "test.txt")

	initial := []byte("initial content\n")
	if err := WriteFileAtomic(targetFile, initial, 0600); err != nil {
		t.Fatalf("WriteFileAtomic failed: %v", err)
	}

	got, err := os.ReadFile(targetFile)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if !bytes.Equal(got, initial) {
		t.Errorf("got %q, want %q", got, initial)
	}

	updated := []byte("updated content\n")
	if err := WriteFileAtomicNoSync(targetFile, updated, 0600); err != nil {
		t.Fatalf("WriteFileAtomicNoSync failed: %v", err)
	}
	got, err = os.ReadFile(targetFile)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if !bytes.Equal(got, updated) {
		t.Errorf("got %q, want %q", got, updated)
	}
}
