package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cosi.sock")
	if got, err := prepareSocket("unix://" + path); err != nil || got != path {
		t.Fatalf("fresh path: %q %v", got, err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := prepareSocket(path); err != nil || got != path {
		t.Fatalf("stale socket: %q %v", got, err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("stale socket not removed")
	}
}
