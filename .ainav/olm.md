# OLM Bundle Navigation

| Area | Source |
|---|---|
| Pipeline (helm template, filter, operator-sdk, relatedImages, validate) | `scripts/olm/build-bundle.sh` |
| Dev publish (operator + bundle + cumulative catalog) | `scripts/olm/publish-dev.sh`, `make build-olm-dev` |
| Make targets | `Makefile` (`bundle`, `bundle-build`, `bundle-push`, `bundle-run`, `catalog-build`, `catalog-push`, `opm`, `operator-sdk`) |
| Helm values profile | `charts/weka-operator/values-olm.yaml` |
| Privileged SCC RBAC (OLM replacement for chart SCCs) | `charts/weka-operator/templates/ocp_privileged_scc_rbac.yaml` |
| Base CSV (CRD descriptions, annotations) | `config/manifests/bases/weka-operator.clusterserviceversion.yaml` |
| CSV icon (embedded by `build-bundle.sh`) | `config/manifests/weka-operator-icon.svg` |
| Webhook drift test, OLM-mode cert/VWC handling | `internal/admission/olm_test.go`, `internal/admission/manager.go` (`Prepare`) |
| Scorecard config | `config/scorecard/config.yaml` |
| alm-examples sources | `doc/examples/` (see [examples](examples/index.md)) |
| Generated, gitignored | `bundle/`, `bundle.Dockerfile`, `bin/catalog*` |
