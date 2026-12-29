package services

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/weka/weka-operator/internal/config"
)

func boolPtr(b bool) *bool { return &b }

// failingListClient stands in for an unsynced informer at startup or a cancelled reconcile context.
type failingListClient struct {
	client.Client
	lists int
}

func (c *failingListClient) List(context.Context, client.ObjectList, ...client.ListOption) error {
	c.lists++
	return errors.New("cache not synced")
}

func configPolicy(name, namespace string, forceBuilderCli bool) *weka.WekaPolicy {
	return &weka.WekaPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: weka.WekaPolicySpec{
			Payload: weka.PolicyPayload{
				Configuration: &weka.ConfigurationPayload{
					Drivers: &weka.DriversSpec{ForceBuilderCli: boolPtr(forceBuilderCli)},
				},
			},
		},
	}
}

// invalidConfigPolicy combines a configuration payload with a runnable one, which GetType rejects.
func invalidConfigPolicy(name, namespace string) *weka.WekaPolicy {
	policy := configPolicy(name, namespace, true)
	policy.Spec.Payload.SignDrives = &weka.SignDrivesPayload{}
	return policy
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := weka.AddToScheme(scheme); err != nil {
		t.Fatalf("add weka scheme: %v", err)
	}
	return scheme
}

// useNamespace pins the operator namespace so util.GetPodNamespace resolves inside a test process.
func useNamespace(t *testing.T, namespace string) {
	t.Helper()
	previous := config.Config.OperatorPodNamespace
	config.Config.OperatorPodNamespace = namespace
	t.Cleanup(func() { config.Config.OperatorPodNamespace = previous })
}

func clientWith(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build()
}

func TestSettingsFromPayload(t *testing.T) {
	cases := []struct {
		name    string
		payload *weka.ConfigurationPayload
		want    bool
	}{
		{"nil payload keeps the default", nil, false},
		{"nil drivers section keeps the default", &weka.ConfigurationPayload{}, false},
		{"nil field keeps the default", &weka.ConfigurationPayload{Drivers: &weka.DriversSpec{}}, false},
		{"explicit false", &weka.ConfigurationPayload{Drivers: &weka.DriversSpec{ForceBuilderCli: boolPtr(false)}}, false},
		{"explicit true", &weka.ConfigurationPayload{Drivers: &weka.DriversSpec{ForceBuilderCli: boolPtr(true)}}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SettingsFromPayload(tc.payload).Drivers.ForceBuilderCli; got != tc.want {
				t.Errorf("ForceBuilderCli = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSettingsFromPayload_PodRotation(t *testing.T) {
	if SettingsFromPayload(nil).PodRotation.Enabled {
		t.Fatal("default must be false")
	}
	on := true
	got := SettingsFromPayload(&weka.ConfigurationPayload{PodRotation: &weka.PodRotationSpec{Enabled: &on}})
	if !got.PodRotation.Enabled {
		t.Fatal("payload enabled not applied")
	}
	if SettingsFromPayload(&weka.ConfigurationPayload{PodRotation: &weka.PodRotationSpec{}}).PodRotation.Enabled {
		t.Fatal("nil field must keep the default")
	}
}

// Resolution has exactly three outcomes: a single valid policy applies, no policy at all means the
// built-in defaults, and anything else means no usable configuration.
func TestResolveConfigurationSettings(t *testing.T) {
	useNamespace(t, "weka-operator-system")
	ctx := context.Background()

	t.Run("one valid policy applies", func(t *testing.T) {
		got, err := ResolveConfigurationSettings(ctx, clientWith(t, configPolicy("configuration", "weka-operator-system", true)))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !got.Drivers.ForceBuilderCli {
			t.Error("ForceBuilderCli = false, want the policy value")
		}
	})

	t.Run("no policy is not an error", func(t *testing.T) {
		got, err := ResolveConfigurationSettings(ctx, clientWith(t))
		if err != nil {
			t.Fatalf("no configuration policy must resolve to defaults, got error: %v", err)
		}
		if !reflect.DeepEqual(got, DefaultConfigurationSettings()) {
			t.Errorf("got %+v, want the built-in defaults", got)
		}
	})

	t.Run("a policy in a tenant namespace is not seen", func(t *testing.T) {
		got, err := ResolveConfigurationSettings(ctx, clientWith(t, configPolicy("configuration", "tenant-a", true)))
		if err != nil || got.Drivers.ForceBuilderCli {
			t.Errorf("tenant policy leaked into install-wide settings: %+v, err=%v", got, err)
		}
	})

	t.Run("two policies cannot be chosen between", func(t *testing.T) {
		_, err := ResolveConfigurationSettings(ctx, clientWith(t,
			configPolicy("configuration-a", "weka-operator-system", true),
			configPolicy("configuration-b", "weka-operator-system", false),
		))
		if err == nil {
			t.Error("expected an error for two configuration policies")
		}
	})

	t.Run("a policy the controller rejects is an error, not a fallback", func(t *testing.T) {
		_, err := ResolveConfigurationSettings(ctx, clientWith(t, invalidConfigPolicy("broken", "weka-operator-system")))
		if err == nil {
			t.Error("expected an error for a policy GetType rejects")
		}
	})

	t.Run("a malformed policy of another kind is ignored", func(t *testing.T) {
		// two runnable payloads - GetType rejects it, but it is not a configuration policy, so it
		// is the policy controller's problem and must not make configuration unavailable
		other := &weka.WekaPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "weka-operator-system"},
			Spec: weka.WekaPolicySpec{Payload: weka.PolicyPayload{
				SignDrives:     &weka.SignDrivesPayload{},
				DiscoverDrives: &weka.DiscoverDrivesPayload{},
			}},
		}
		if _, err := ResolveConfigurationSettings(ctx, clientWith(t, other)); err != nil {
			t.Errorf("an unrelated malformed policy must not break configuration: %v", err)
		}
	})

	t.Run("an unreadable list is an error", func(t *testing.T) {
		if _, err := ResolveConfigurationSettings(ctx, &failingListClient{Client: clientWith(t)}); err == nil {
			t.Error("expected an error when the list fails")
		}
	})
}

func TestGetSettingsServesResolvedValue(t *testing.T) {
	useNamespace(t, "weka-operator-system")
	svc := newSettingsService()

	svc.refresh(context.Background(), clientWith(t, configPolicy("configuration", "weka-operator-system", true)))

	if got := svc.get(context.Background()).Drivers.ForceBuilderCli; !got {
		t.Error("ForceBuilderCli = false, want the resolved value")
	}
}

// A failure must not serve anything: no built-in defaults, and no previously resolved value. That
// substitution is what makes a running operator behave differently from a restarted one.
func TestGetSettingsBlocksWhenUnresolvable(t *testing.T) {
	useNamespace(t, "weka-operator-system")
	svc := newSettingsService()

	// a good value first, so the test proves the previous value is dropped rather than never set
	svc.refresh(context.Background(), clientWith(t, configPolicy("configuration", "weka-operator-system", true)))
	if !svc.get(context.Background()).Drivers.ForceBuilderCli {
		t.Fatal("seed resolution did not take")
	}

	svc.refresh(context.Background(), &failingListClient{Client: clientWith(t)})

	// Known-bad must fail immediately. Callers run on a shared reconcile worker pool, so parking
	// one for settingsWaitTimeout would starve every other object the controller serves.
	defer func() {
		if recover() == nil {
			t.Error("expected a panic: after a failed resolution there is nothing safe to serve")
		}
	}()

	start := time.Now()
	defer func() {
		if waited := time.Since(start); waited > time.Second {
			t.Errorf("blocked for %s on a known-bad configuration; it must not wait", waited)
		}
	}()

	svc.get(context.Background())
}

// Before anything has been resolved there is nothing to fail fast on, so a caller waits out the
// startup race rather than panicking on a configuration that may be moments from being readable.
func TestGetSettingsWaitsBeforeTheFirstAttempt(t *testing.T) {
	useNamespace(t, "weka-operator-system")
	svc := newSettingsService()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	defer func() {
		if recover() == nil {
			t.Error("expected a panic once the context ended while still uninitialised")
		}
	}()

	start := time.Now()
	defer func() {
		if waited := time.Since(start); waited < 50*time.Millisecond {
			t.Errorf("returned after %s; an uninitialised service must wait for the first resolution", waited)
		}
	}()

	svc.get(ctx)
}

// Recovery is what the background refresh is for: nothing else would retry after a failure.
func TestGetSettingsRecoversAfterTransientFailure(t *testing.T) {
	useNamespace(t, "weka-operator-system")
	svc := newSettingsService()
	good := clientWith(t, configPolicy("configuration", "weka-operator-system", true))

	svc.refresh(context.Background(), &failingListClient{Client: good})
	svc.refresh(context.Background(), good)

	if got := svc.get(context.Background()).Drivers.ForceBuilderCli; !got {
		t.Error("a later successful resolution must unblock callers")
	}
}

func TestSettingsFromPayloadCsi(t *testing.T) {
	defaults := DefaultConfigurationSettings().Csi

	t.Run("nil payload, nil csi block and nil fields keep the defaults", func(t *testing.T) {
		for name, payload := range map[string]*weka.ConfigurationPayload{
			"nil payload":   nil,
			"nil csi block": {},
			"nil fields":    {Csi: &weka.CsiSpec{}},
		} {
			if got := SettingsFromPayload(payload).Csi; got != defaults {
				t.Errorf("%s: got %+v, want %+v", name, got, defaults)
			}
		}
	})

	t.Run("installationEnabled falls back to the operator env and the policy overrides it", func(t *testing.T) {
		prev := config.Config.Csi.Enabled
		t.Cleanup(func() { config.Config.Csi.Enabled = prev })

		config.Config.Csi.Enabled = true
		if !SettingsFromPayload(&weka.ConfigurationPayload{Csi: &weka.CsiSpec{}}).Csi.InstallationEnabled {
			t.Error("unset field must follow the env (true)")
		}
		if SettingsFromPayload(&weka.ConfigurationPayload{Csi: &weka.CsiSpec{InstallationEnabled: boolPtr(false)}}).Csi.InstallationEnabled {
			t.Error("policy false must win over env true")
		}
		config.Config.Csi.Enabled = false
		if SettingsFromPayload(nil).Csi.InstallationEnabled {
			t.Error("no policy must follow the env (false)")
		}
		if !SettingsFromPayload(&weka.ConfigurationPayload{Csi: &weka.CsiSpec{InstallationEnabled: boolPtr(true)}}).Csi.InstallationEnabled {
			t.Error("policy true must win over env false")
		}
	})

	t.Run("cosi installationEnabled falls back to the operator env and the policy overrides it", func(t *testing.T) {
		prev := config.Config.Cosi.Enabled
		t.Cleanup(func() { config.Config.Cosi.Enabled = prev })

		config.Config.Cosi.Enabled = true
		if !SettingsFromPayload(&weka.ConfigurationPayload{Cosi: &weka.CosiSpec{}}).Cosi.InstallationEnabled {
			t.Error("unset field must follow the env (true)")
		}
		if SettingsFromPayload(&weka.ConfigurationPayload{Cosi: &weka.CosiSpec{InstallationEnabled: boolPtr(false)}}).Cosi.InstallationEnabled {
			t.Error("policy false must win over env true")
		}
		config.Config.Cosi.Enabled = false
		if SettingsFromPayload(nil).Cosi.InstallationEnabled {
			t.Error("no policy must follow the env (false)")
		}
	})

	t.Run("explicit false beats the default true", func(t *testing.T) {
		got := SettingsFromPayload(&weka.ConfigurationPayload{
			Csi: &weka.CsiSpec{MetricsEnabled: boolPtr(false)},
		}).Csi
		if got.MetricsEnabled {
			t.Error("MetricsEnabled = true, want the explicit false to win")
		}
		if got.FsGroupPolicy != defaults.FsGroupPolicy {
			t.Error("an unset sibling must keep its default")
		}
	})

	t.Run("fsGroupPolicy override applies", func(t *testing.T) {
		none := "None"
		got := SettingsFromPayload(&weka.ConfigurationPayload{
			Csi: &weka.CsiSpec{FsGroupPolicy: &none},
		}).Csi
		if got.FsGroupPolicy != storagev1.NoneFSGroupPolicy {
			t.Errorf("FsGroupPolicy = %q, want %q", got.FsGroupPolicy, storagev1.NoneFSGroupPolicy)
		}
	})

	t.Run("manageNfsPermissions defaults to false and honours an explicit value", func(t *testing.T) {
		if defaults.ManageNfsPermissions {
			t.Error("default ManageNfsPermissions = true, want false")
		}
		if SettingsFromPayload(&weka.ConfigurationPayload{Csi: &weka.CsiSpec{}}).Csi.ManageNfsPermissions {
			t.Error("unset ManageNfsPermissions resolved to true")
		}
		got := SettingsFromPayload(&weka.ConfigurationPayload{
			Csi: &weka.CsiSpec{ManageNfsPermissions: boolPtr(true)},
		}).Csi
		if !got.ManageNfsPermissions {
			t.Error("ManageNfsPermissions = false, want the explicit true")
		}
	})
}

func TestSettingsFromPayloadScheduling(t *testing.T) {
	if DefaultConfigurationSettings().Scheduling.TolerateCordon {
		t.Error("default TolerateCordon = true, want false")
	}

	tests := []struct {
		name    string
		payload *weka.ConfigurationPayload
		want    bool
	}{
		{name: "nil payload", payload: nil, want: false},
		{name: "no scheduling section", payload: &weka.ConfigurationPayload{}, want: false},
		{
			name:    "scheduling section with the field unset",
			payload: &weka.ConfigurationPayload{Scheduling: &weka.SchedulingSpec{}},
			want:    false,
		},
		{
			name:    "explicit true",
			payload: &weka.ConfigurationPayload{Scheduling: &weka.SchedulingSpec{TolerateCordon: boolPtr(true)}},
			want:    true,
		},
		{
			name:    "explicit false",
			payload: &weka.ConfigurationPayload{Scheduling: &weka.SchedulingSpec{TolerateCordon: boolPtr(false)}},
			want:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SettingsFromPayload(tc.payload).Scheduling.TolerateCordon; got != tc.want {
				t.Errorf("TolerateCordon = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSettingsFromPayloadClientsTolerateAll(t *testing.T) {
	if DefaultConfigurationSettings().Scheduling.ClientsTolerateAll {
		t.Error("default ClientsTolerateAll = true, want false")
	}
	for _, v := range []bool{true, false} {
		got := SettingsFromPayload(&weka.ConfigurationPayload{Scheduling: &weka.SchedulingSpec{ClientsTolerateAll: boolPtr(v)}}).Scheduling
		if got.ClientsTolerateAll != v || got.TolerateCordon {
			t.Errorf("clientsTolerateAll=%v resolved to %+v", v, got)
		}
	}
}

func TestSettingsFromPayloadNodeAgent(t *testing.T) {
	defaults := DefaultConfigurationSettings().NodeAgent

	t.Run("no section keeps the defaults", func(t *testing.T) {
		if got := SettingsFromPayload(&weka.ConfigurationPayload{}).NodeAgent; !reflect.DeepEqual(got, defaults) {
			t.Errorf("NodeAgent = %+v, want defaults %+v", got, defaults)
		}
	})

	t.Run("defaults match the previous chart values", func(t *testing.T) {
		if defaults.PersistencePath != "/opt/k8s-weka" || defaults.KubeletPath != "/var/lib/kubelet" || defaults.DevicePluginEnabled {
			t.Errorf("unexpected path/device plugin defaults: %+v", defaults)
		}
		if got := defaults.UpdateStrategy.RollingUpdate.MaxUnavailable.String(); got != "100%" {
			t.Errorf("maxUnavailable = %s, want 100%%", got)
		}
		if !reflect.DeepEqual(defaults.Tolerations, []corev1.Toleration{{Operator: corev1.TolerationOpExists}}) {
			t.Errorf("tolerations = %+v", defaults.Tolerations)
		}
	})

	t.Run("fields override independently", func(t *testing.T) {
		maxUnavailable := intstr.FromInt32(1)
		path := "/root/k8s-weka"
		got := SettingsFromPayload(&weka.ConfigurationPayload{NodeAgent: &weka.NodeAgentSpec{
			UpdateStrategy:  &appsv1.DaemonSetUpdateStrategy{Type: appsv1.RollingUpdateDaemonSetStrategyType, RollingUpdate: &appsv1.RollingUpdateDaemonSet{MaxUnavailable: &maxUnavailable}},
			PersistencePath: &path,
			NodeSelector:    map[string]string{"role": "backend"},
			DevicePlugin:    &weka.NodeAgentDevicePluginSpec{Enabled: boolPtr(true)},
		}}).NodeAgent

		if got.UpdateStrategy.RollingUpdate.MaxUnavailable.IntValue() != 1 {
			t.Errorf("updateStrategy not applied: %+v", got.UpdateStrategy)
		}
		if got.PersistencePath != path || !got.DevicePluginEnabled || got.NodeSelector["role"] != "backend" {
			t.Errorf("overrides not applied: %+v", got)
		}
		if got.KubeletPath != defaults.KubeletPath || !reflect.DeepEqual(got.Resources, defaults.Resources) || !reflect.DeepEqual(got.Affinity, defaults.Affinity) {
			t.Errorf("untouched fields drifted from the defaults: %+v", got)
		}
	})
}

func TestSettingsFromPayloadLeaderElection(t *testing.T) {
	want := LeaderElectionSettings{LeaseDuration: 15 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 2 * time.Second}
	for name, payload := range map[string]*weka.ConfigurationPayload{
		"nil payload":          nil,
		"nil leaderElection":   {},
		"empty leaderElection": {LeaderElection: &weka.LeaderElectionSpec{}},
	} {
		if got := SettingsFromPayload(payload).LeaderElection; got != want {
			t.Errorf("%s: got %+v, want defaults %+v", name, got, want)
		}
	}

	got := SettingsFromPayload(&weka.ConfigurationPayload{LeaderElection: &weka.LeaderElectionSpec{
		LeaseDuration: &metav1.Duration{Duration: time.Minute},
		RenewDeadline: &metav1.Duration{Duration: 40 * time.Second},
		RetryPeriod:   &metav1.Duration{Duration: 5 * time.Second},
	}}).LeaderElection
	if want := (LeaderElectionSettings{LeaseDuration: time.Minute, RenewDeadline: 40 * time.Second, RetryPeriod: 5 * time.Second}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestSettingsFromPayloadCsiAccessibleLabel(t *testing.T) {
	for name, payload := range map[string]*weka.ConfigurationPayload{
		"nil payload": nil,
		"nil csi":     {},
		"empty csi":   {Csi: &weka.CsiSpec{}},
	} {
		got := SettingsFromPayload(payload).Csi
		if got.StatsFreshness != 2*time.Minute || got.UnknownTimeout != 5*time.Minute || got.SystemicFailureThreshold != 80 {
			t.Errorf("%s: got %+v, want defaults", name, got)
		}
	}

	threshold := int32(50)
	got := SettingsFromPayload(&weka.ConfigurationPayload{Csi: &weka.CsiSpec{
		StatsFreshness:           &metav1.Duration{Duration: time.Minute},
		UnknownTimeout:           &metav1.Duration{Duration: 10 * time.Minute},
		SystemicFailureThreshold: &threshold,
	}}).Csi
	if got.StatsFreshness != time.Minute || got.UnknownTimeout != 10*time.Minute || got.SystemicFailureThreshold != 50 {
		t.Errorf("overrides not applied: %+v", got)
	}
}

func TestSettingsFromPayloadContainerHealth(t *testing.T) {
	for name, payload := range map[string]*weka.ConfigurationPayload{
		"nil payload":           nil,
		"nil containerHealth":   {},
		"empty containerHealth": {ContainerHealth: &weka.ContainerHealthSpec{}},
	} {
		if got := SettingsFromPayload(payload).ContainerHealth.UnreachableTimeout; got != 5*time.Minute {
			t.Errorf("%s: got %v, want 5m", name, got)
		}
	}

	got := SettingsFromPayload(&weka.ConfigurationPayload{ContainerHealth: &weka.ContainerHealthSpec{
		UnreachableTimeout: &metav1.Duration{Duration: 30 * time.Second},
	}}).ContainerHealth.UnreachableTimeout
	if got != 30*time.Second {
		t.Errorf("override not applied: %v", got)
	}
}

func TestSettingsFromPayload_Backends(t *testing.T) {
	on, custom, empty := true, "example.com/drain", ""
	for _, tc := range []struct {
		name       string
		spec       *weka.SchedulingSpec
		tolerate   bool
		annotation string
	}{
		{name: "default", annotation: "weka.io/drain-backends"},
		{name: "unset fields", spec: &weka.SchedulingSpec{}, annotation: "weka.io/drain-backends"},
		{name: "custom", spec: &weka.SchedulingSpec{BackendsTolerateCordon: &on, BackendsDrainAnnotation: &custom}, tolerate: true, annotation: custom},
		{name: "empty disables", spec: &weka.SchedulingSpec{BackendsDrainAnnotation: &empty}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := SettingsFromPayload(&weka.ConfigurationPayload{Scheduling: tc.spec}).Scheduling
			if got.BackendsTolerateCordon != tc.tolerate || got.BackendsDrainAnnotation != tc.annotation {
				t.Errorf("scheduling = %+v, want tolerate=%v annotation=%q", got, tc.tolerate, tc.annotation)
			}
			if got.CordonTolerant() {
				t.Error("CordonTolerant is about clients and must not follow backendsTolerateCordon")
			}
		})
	}
}
