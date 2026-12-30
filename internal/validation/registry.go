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

	// Update registries: validators that compare old and new objects. They also run on create, with a
	// nil oldObj, and each must handle that.
	WekaClusterUpdate = []UpdateValidator{
		&clusterCoresDecrease{},
		&clusterSizingModeFlip{},
		&clusterIpRanges{},
		&clusterIpRangesCrossCluster{},
		&clusterRoleCountDecrease{},
		&unsafeNonExclusiveCpuPolicy{},
	}
	WekaContainerUpdate = []UpdateValidator{
		&containerCoresDecrease{},
		&unsafeNonExclusiveCpuPolicy{},
	}
	WekaClientUpdate = []UpdateValidator{
		&clientCoresDecrease{},
		&clientCpuPolicyCoreIds{},
		&unsafeNonExclusiveCpuPolicy{},
	}
)
