package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestReadSites(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hosts.txt")
	os.WriteFile(p, []byte("# Web Data Commons hosts\nExample.org\n\nexample.org  # duplicate\nhttp://127.0.0.1:8080\n  tube.example  \n"), 0o600)
	got, err := readSites(p)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://example.org", "http://127.0.0.1:8080", "https://tube.example"}
	if !slices.Equal(got, want) {
		t.Fatalf("readSites = %v, want %v", got, want)
	}
	if _, err := readSites(filepath.Join(t.TempDir(), "missing.txt")); err == nil {
		t.Fatal("missing file accepted")
	}
}
