package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	"github.com/weka/go-weka-observability/instrumentation"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

type CatalogRefusal int

const (
	CatalogRefusalUnknown CatalogRefusal = iota
	CatalogRefusalNotSetup
	CatalogRefusalAlreadySetup
	CatalogRefusalIndexingEnabled
	CatalogRefusalMetadataNotEmpty
	CatalogRefusalTaskRunning
)

// CatalogError is a refusal printed by a `weka catalog` command; Msg is WEKA's stderr text and Err the exec error.
type CatalogError struct {
	Refusal CatalogRefusal
	Msg     string
	Err     error
}

func (e *CatalogError) Error() string {
	return e.Msg
}

func (e *CatalogError) Unwrap() error {
	return e.Err
}

type catalogFragment struct {
	text    string
	refusal CatalogRefusal
}

// WEKA reports every refusal as free text on stderr (exit 50, empty stdout); order matters where one message
// would match two fragments.
var catalogFragments = []catalogFragment{
	{"catalog cluster is not setup", CatalogRefusalNotSetup},
	{"nothing to destroy", CatalogRefusalNotSetup},
	{"already setup", CatalogRefusalAlreadySetup},
	{"indexing is enabled", CatalogRefusalIndexingEnabled},
	{"metadata is not empty", CatalogRefusalMetadataNotEmpty},
	{"is running", CatalogRefusalTaskRunning},
	{"still running", CatalogRefusalTaskRunning},
	{"please wait", CatalogRefusalTaskRunning},
}

func classifyCatalogError(stderr string) CatalogRefusal {
	lower := strings.ToLower(stderr)
	for _, f := range catalogFragments {
		if strings.Contains(lower, f.text) {
			return f.refusal
		}
	}
	return CatalogRefusalUnknown
}

func newCatalogError(stderr string, err error) *CatalogError {
	msg := strings.TrimSpace(stderr)
	return &CatalogError{Refusal: classifyCatalogError(msg), Msg: msg, Err: err}
}

// CatalogHostStatus is one row of `weka catalog cluster status -J`; the memory fields are the leader's view of
// the host.
type CatalogHostStatus struct {
	Hostname     string `json:"hostName"`
	Memory       string `json:"memoryState"`
	MemoryReason string `json:"memoryReason"`
	MemoryTarget int64  `json:"memoryTargetBytes"`
	MemoryMapped int64  `json:"memoryMappedBytes"`
}

func parseCatalogClusterStatus(payload []byte) ([]CatalogHostStatus, error) {
	var hosts []CatalogHostStatus
	if err := json.Unmarshal(payload, &hosts); err != nil {
		return nil, errors.Wrap(err, "failed to unmarshal catalog cluster status")
	}
	return hosts, nil
}

func (c *CliWekaService) runCatalogCmd(ctx context.Context, name string, cmd []string) ([]byte, error) {
	ctx, spanLogger := instrumentation.CreateLogSpan(ctx, name)
	defer spanLogger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return nil, err
	}

	stdout, stderr, err := executor.ExecNamed(ctx, name, cmd)
	if err != nil {
		if stderr.Len() == 0 {
			return nil, fmt.Errorf("failed to run command %s: %w", strings.Join(cmd, " "), err)
		}
		return nil, newCatalogError(stderr.String(), err)
	}
	return stdout.Bytes(), nil
}

func isCatalogNotSetUp(err error) bool {
	var catalogErr *CatalogError
	return errors.As(err, &catalogErr) && catalogErr.Refusal == CatalogRefusalNotSetup
}

func (c *CliWekaService) GetCatalogClusterStatus(ctx context.Context) ([]CatalogHostStatus, bool, error) {
	out, err := c.runCatalogCmd(ctx, "GetCatalogClusterStatus", []string{"wekaauthcli", "catalog", "cluster", "status", "-J"})
	if err != nil {
		if isCatalogNotSetUp(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	hosts, err := parseCatalogClusterStatus(out)
	if err != nil {
		return nil, false, err
	}
	return hosts, true, nil
}

func (c *CliWekaService) CreateCatalogCluster(ctx context.Context, indexFs string) error {
	_, err := c.runCatalogCmd(ctx, "CreateCatalogCluster", []string{"wekaauthcli", "catalog", "cluster", "create", indexFs})
	return err
}

func (c *CliWekaService) SetCatalogIndexing(ctx context.Context, enabled bool) error {
	_, err := c.runCatalogCmd(ctx, "SetCatalogIndexing", []string{
		"wekaauthcli", "catalog", "config", "update", "--index-enabled", strconv.FormatBool(enabled),
	})
	return err
}

func (c *CliWekaService) UpdateCatalogConfig(ctx context.Context, cfg *weka.CatalogConfig) error {
	_, err := c.runCatalogCmd(ctx, "UpdateCatalogConfig", catalogConfigUpdateCmd(cfg))
	return err
}

// catalogConfigUpdateCmd relies on the CRD defaults: every field is set on an object read from the API server.
func catalogConfigUpdateCmd(cfg *weka.CatalogConfig) []string {
	ret := cfg.Retention
	return []string{
		"wekaauthcli", "catalog", "config", "update",
		"--index-enabled", strconv.FormatBool(!cfg.PauseIngestion),
		"--index-interval", cfg.IndexInterval,
		"--keep-hourly", strconv.Itoa(*ret.KeepHourly),
		"--keep-daily", strconv.Itoa(*ret.KeepDaily),
		"--keep-weekly", strconv.Itoa(*ret.KeepWeekly),
		"--keep-monthly", strconv.Itoa(*ret.KeepMonthly),
	}
}

func (c *CliWekaService) DeleteAllCatalogMetadata(ctx context.Context) error {
	_, err := c.runCatalogCmd(ctx, "DeleteAllCatalogMetadata", []string{"wekaauthcli", "catalog", "metadata", "delete-all", "-f"})
	return err
}

func (c *CliWekaService) DestroyCatalogCluster(ctx context.Context) error {
	_, err := c.runCatalogCmd(ctx, "DestroyCatalogCluster", []string{"wekaauthcli", "catalog", "cluster", "destroy", "-f"})
	return err
}
