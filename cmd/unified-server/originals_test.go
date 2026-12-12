package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteOriginalKeepsBytesAndNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	data := []byte("$BNRDD,1,2026-01-01T00:00:00Z\n")
	if err := writeOriginal(dir, "abCDef", "../../evil name.log", data); err != nil {
		t.Fatal(err)
	}
	if err := writeOriginal(dir, "abCDef", "../../evil name.log", []byte("second")); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(dir, "ab", "abCDef", "evil_name.log")
	got, err := os.ReadFile(first)
	if err != nil || string(got) != string(data) {
		t.Fatalf("first file wrong: %v %q", err, got)
	}
	if _, err := os.Stat(filepath.Join(dir, "ab", "abCDef", "evil_name_1.log")); err != nil {
		t.Fatalf("second copy missing: %v", err)
	}
}

func TestOriginalS3Key(t *testing.T) {
	got := originalS3Key("uploads/simplemap/source/", "8iHzSy", "a b.log")
	if want := "uploads/simplemap/source/8iHzSy/a_b.log"; got != want {
		t.Fatalf("got %s want %s", got, want)
	}
}
