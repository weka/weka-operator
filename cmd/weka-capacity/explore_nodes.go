package main

import (
	"context"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/capacityplanner/inventory"
)

// exploreNodesCommand renders the per-node capacity/resource landscape independent of any cluster.
type exploreNodesCommand struct {
	Selector    string          `long:"selector" default:"weka.io/supports-backends=true" description:"Node label selector (k=v[,k=v...]); default selects backend nodes"`
	FDLabel     string          `long:"fd-label" description:"Failure-domain label key (label-based FD mode); default AUTO = FD per host"`
	Detail      string          `long:"detail" description:"Show the WekaContainers consuming this specific node"`
	Constraints constraintFlags `group:"Constraint overrides (used to charge existing containers' footprint)"`
}

func (cmd *exploreNodesCommand) Execute(_ []string) error {
	c, err := newClient()
	if err != nil {
		return err
	}
	nodes, err := cmd.run(context.Background(), c, opts.OperatorNamespace)
	if err != nil {
		return err
	}
	if opts.Output == "json" {
		s, err := renderNodesJSON(nodes)
		if err != nil {
			return err
		}
		return writeOutput(s)
	}
	return writeOutput(renderNodesTable(nodes, cmd.Detail))
}

func (cmd *exploreNodesCommand) run(ctx context.Context, c client.Client, operatorNamespace string) ([]inventory.NodeDetail, error) {
	cons, err := loadConstraints(ctx, c, operatorNamespace, &cmd.Constraints)
	if err != nil {
		return nil, err
	}
	selector, err := parseSelector(cmd.Selector)
	if err != nil {
		return nil, inputError{err}
	}
	var fd *weka.FailureDomain
	if cmd.FDLabel != "" {
		lbl := cmd.FDLabel
		fd = &weka.FailureDomain{Label: &lbl}
	}
	return inventory.NewCollector(c).ExploreNodes(ctx, selector, fd, cons)
}
