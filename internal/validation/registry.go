package validation

// Per-CRD registries. Append a validator here to enable it. The
// admission defaults table (internal/admission/defaults.go) must have a
// matching row; ValidateRegistry() enforces this at startup.
var (
	WekaCluster = []Validator{
		&clusterMinDrivesFeasibility{},
		&clusterMinDrivesLargeFloor{},
		&clusterMinDrivesSmallAdvisory{},
		&clusterSelectedNodesCount{},
		&clusterDriversDistServiceExists{},
		&clusterCoresAvailable{},
		&clusterHugepagesAvailable{},
		&clusterSignedDrives{},
		&clusterDrivesUnsignedAdvisory{},
		&clusterNetworkEthdevice{},
		&clusterDriveComputeCoreRatio{},
		&clusterComputeDriveCoresFloor{},
		&clusterDriveCoresBelowCapacity{},
		&clusterNumDrivesBelowRequiredCores{},
		&clusterAutoFullDrivesMinNodes{},
		&clusterAutoFullDrivesPins{},
		&clusterCoresPerContainerLimit{},
		&clusterMinContainers{},
		&clusterCatalogRequirements{},
		&clusterCatalogLayout{},
		&clusterCatalogRetention{},
		&clusterCapacityProtection{},
		&clusterCapacityMinDriveContainers{},
		&clusterCapacityChunkFeasibility{},
		&clusterSkipDefaultFs{},
		&clusterPodspecSyntax{},
		&clusterExtraVolumes{},
		&clusterWekahomeCacertUsable{},
	}
	WekaClient = []Validator{
		&clientTargetClusterExists{},
		&clientPodspecSyntax{},
		&clientExtraVolumes{},
		&clientWekahomeCacertNotInherited{},
		&clientWekahomeCacertUsable{},
	}

	// Update-only registries: validators that require both old and new objects.
	// WekaClusterUpdate also runs on WekaCluster create, with a nil oldObj.
	WekaClusterUpdate = []UpdateValidator{
		&clusterCoresDecrease{},
		&clusterSizingModeFlip{},
		&clusterIpRanges{},
		&clusterIpRangesCrossCluster{},
		&clusterRoleCountDecrease{},
	}
	WekaContainerUpdate = []UpdateValidator{
		&containerCoresDecrease{},
	}
	// Also run on WekaClient create, with a nil oldObj.
	WekaClientUpdate = []UpdateValidator{
		&clientCoresDecrease{},
		&clientCpuPolicyCoreIds{},
	}
)
