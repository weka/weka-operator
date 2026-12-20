package wekacontainer

import (
	"slices"
	"strings"
	"testing"
)

func TestDriversCheckCommand(t *testing.T) {
	files := []string{"driver-igb-uio-aaaa-ksig.zip", "weka-driver-bbbb-ksig.zip"}

	name, cmd := driversCheckCommand(&BuiltDriversResult{WekaVersion: "5.1.50", KernelSignature: "ksig", DriverFiles: files})
	if name != "CheckDriverFiles" {
		t.Fatalf("with driver files: got %q, want CheckDriverFiles", name)
	}
	if !slices.Equal(cmd[len(cmd)-len(files):], files) {
		t.Errorf("driver files must be passed as positional args, got %q", cmd)
	}

	name, cmd = driversCheckCommand(&BuiltDriversResult{WekaVersion: "5.1.50", KernelSignature: "ksig"})
	if name != "DownloadDrivers" {
		t.Fatalf("without driver files: got %q, want DownloadDrivers", name)
	}
	if script := cmd[len(cmd)-1]; !strings.Contains(script, "--version 5.1.50 --kernel-signature ksig") {
		t.Errorf("fallback must run the CLI for the built version, got %q", script)
	}
}
