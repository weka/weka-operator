package domain

const (
	WekaLabelClusterId         = "weka.io/cluster-id"
	WekaLabelClusterName       = "weka.io/cluster-name"
	WekaLabelTargetClusterName = "weka.io/target-cluster-name"
	WekaLabelMode              = "weka.io/mode"
	WekaLabelNotReady          = "weka.io/not-ready"
	WekaLabelClientName        = "weka.io/client-name"
	LabelCreatedBy             = "app.kubernetes.io/created-by"
	LabelCreatedByWeka         = "weka-operator"

	// WekaLabelSsdProxyVersion copies the node's ssdproxy feature flags for the scheduler, through drive pod
	// affinity, and for weka-capacity plan's ssdproxy check; no operator logic reads it.
	WekaLabelSsdProxyVersion = "weka.io/ssdproxy-version"
)
