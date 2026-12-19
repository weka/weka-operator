package services

import (
	"slices"
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

func TestClassifyCatalogError(t *testing.T) {
	tests := []struct {
		name   string
		stderr string
		want   CatalogRefusal
	}{
		{"status not setup", "error: Catalog cluster is not setup. Please run 'weka catalog cluster add' first.", CatalogRefusalNotSetup},
		{"delete-all not setup", "error: Catalog cluster is not setup.", CatalogRefusalNotSetup},
		{"destroy nothing to destroy", "error: Catalog cluster is not created, nothing to destroy", CatalogRefusalNotSetup},
		{"create already setup", "error: Catalog cluster is already setup", CatalogRefusalAlreadySetup},
		{"indexing enabled", "error: Catalog indexing is enabled. Please run 'weka catalog config update --index-enabled false' first.", CatalogRefusalIndexingEnabled},
		{"metadata not empty", "error: Catalog metadata is not empty, cannot destroy catalog cluster. Please run 'weka catalog metadata delete-all' to delete all metadata", CatalogRefusalMetadataNotEmpty},
		{"no data service up", "error: No catalog DataService process is up, so the catalog metadata cannot be checked. Restart the catalog DataService containers and retry, or retry with --force-cleanup.", CatalogRefusalUnknown},
		{"upgrade in progress", "error: The operation is not allowed because there is an upgrade currently in progress", CatalogRefusalUnknown},
		{"metadata delete job running", "error: Metadata delete job JobId<3> is running for filesystem 'fs1'", CatalogRefusalTaskRunning},
		{"ingest task running", "error: Ingest task CWTaskId<4> is running for filesystem 'fs1', please wait for it to complete", CatalogRefusalTaskRunning},
		{"delete all job running", "error: Metadata delete all job JobId<5> is running", CatalogRefusalTaskRunning},
		{"delete job running retry", "error: Metadata delete job is running, retry after sometime", CatalogRefusalTaskRunning},
		{"ingest tasks please wait", "error: There are Ingest task(s) running, please wait for them to complete", CatalogRefusalTaskRunning},
		{"snapshot cleanup", "error: Catalog snapshot cleanup is still running, please wait for it to complete", CatalogRefusalTaskRunning},
		{"delete task on index fs", "error: Delete task CWTaskId<7> is running on the catalog filesystem, cannot destroy catalog cluster. Wait for it to complete, or destroy with --force-cleanup, which aborts it", CatalogRefusalTaskRunning},
		{"index not setup for a filesystem", "error: Filesystem index is not setup for fs1", CatalogRefusalUnknown},
		{"unknown", "error: something else entirely", CatalogRefusalUnknown},
		{"empty", "", CatalogRefusalUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyCatalogError(tt.stderr); got != tt.want {
				t.Errorf("classifyCatalogError(%q) = %d, want %d", tt.stderr, got, tt.want)
			}
		})
	}
}

func TestNewCatalogError(t *testing.T) {
	err := newCatalogError("error: Catalog cluster is not setup.\n", nil)
	if err.Refusal != CatalogRefusalNotSetup {
		t.Errorf("refusal = %d, want NotSetup", err.Refusal)
	}
	if err.Error() != "error: Catalog cluster is not setup." {
		t.Errorf("message = %q", err.Error())
	}
}

func TestParseCatalogClusterStatus(t *testing.T) {
	payload := `[
	  {"serviceName": "catalog-coordinator", "hostId": "HostId<4>", "hostName": "h-0", "containerName": "ds-0",
	   "hostIp": "10.0.0.1", "state": "ACTIVE", "role": "COORDINATOR", "memoryState": "UP", "memoryReason": "NONE",
	   "memoryTargetBytes": 17179869184, "memoryMappedBytes": 17179869184},
	  {"serviceName": "catalog-worker-1", "hostId": "HostId<5>", "hostName": "h-1", "containerName": "ds-1",
	   "hostIp": "10.0.0.2", "state": "ACTIVE", "role": "WORKER"}
	]`

	hosts, err := parseCatalogClusterStatus([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	want := []CatalogHostStatus{
		{Hostname: "h-0",
			Memory: "UP", MemoryReason: "NONE", MemoryTarget: 17179869184, MemoryMapped: 17179869184},
		{Hostname: "h-1"},
	}
	if len(hosts) != len(want) {
		t.Fatalf("got %d hosts, want %d", len(hosts), len(want))
	}
	for i := range want {
		if hosts[i] != want[i] {
			t.Errorf("host %d = %+v, want %+v", i, hosts[i], want[i])
		}
	}
}

func TestCatalogConfigUpdateCmd(t *testing.T) {
	n := func(v int) *int { return &v }
	base := []string{"wekaauthcli", "catalog", "config", "update"}

	tests := []struct {
		name string
		cfg  *weka.CatalogConfig
		want []string
	}{
		{
			name: "full config",
			cfg: &weka.CatalogConfig{IndexInterval: "1d", Retention: weka.CatalogRetention{
				KeepHourly: n(6), KeepDaily: n(5), KeepWeekly: n(2), KeepMonthly: n(4),
			}},
			want: append(slices.Clone(base), "--index-enabled", "true", "--index-interval", "1d", "--keep-hourly", "6", "--keep-daily", "5", "--keep-weekly", "2", "--keep-monthly", "4"),
		},
		{
			name: "explicit zero is sent",
			cfg: &weka.CatalogConfig{IndexInterval: "1d", Retention: weka.CatalogRetention{
				KeepHourly: n(6), KeepDaily: n(6), KeepWeekly: n(0), KeepMonthly: n(6),
			}},
			want: append(slices.Clone(base), "--index-enabled", "true", "--index-interval", "1d", "--keep-hourly", "6", "--keep-daily", "6", "--keep-weekly", "0", "--keep-monthly", "6"),
		},
		{
			name: "paused turns indexing off",
			cfg: &weka.CatalogConfig{PauseIngestion: true, IndexInterval: "1d", Retention: weka.CatalogRetention{
				KeepHourly: n(6), KeepDaily: n(6), KeepWeekly: n(2), KeepMonthly: n(6),
			}},
			want: append(slices.Clone(base), "--index-enabled", "false", "--index-interval", "1d", "--keep-hourly", "6", "--keep-daily", "6", "--keep-weekly", "2", "--keep-monthly", "6"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := catalogConfigUpdateCmd(tt.cfg); !slices.Equal(got, tt.want) {
				t.Errorf("catalogConfigUpdateCmd = %v, want %v", got, tt.want)
			}
		})
	}
}
