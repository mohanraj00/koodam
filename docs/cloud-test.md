# Public cloud test

The e2e suite in `test/e2e` uses kind by default. The external mode runs the suite on a managed Kubernetes cluster that exists. It installs the release chart with the bundled gateway and the release images. Issue #62 has the plan of the test.

In the external mode, the suite:

- does not build an image;
- does not call `kind load`;
- does not create or delete a cluster;
- runs only the specs with the label `cloud`.

## The checks

| Check | Spec |
|---|---|
| 1 Agent run with a budget and a revoke | `Residual access` in `test/e2e/e2e_test.go`: "runs the sample Agent to Succeeded and leaves no access" and "stops a budget run with an overspend of not more than the largest call" |
| 1 Workspace with `koodam ssh` | `Workspaces` in `test/e2e/workspace_test.go`: "keeps the tmux session after an SSH disconnect" |
| A second developer who gets a deny | `Workspaces` in `test/e2e/workspace_test.go`: "refuses the SSH key of a second developer and still accepts the first developer" |

For check 3, the suite makes a second SSH key in a second temporary HOME. It uses the host entry of `koodam ssh setup` with that key. sshd accepts only the keys in `spec.sshPublicKeys`, so it refuses the second key with `Permission denied (publickey)`. sshd sends this refusal after the key exchange through `koodam tunnel`. Thus the refusal shows that the tunnel was open. Then the first developer connects again.

## Settings

| Variable | Value |
|---|---|
| `E2E_EXTERNAL` | `1` turns on the external mode. |
| `E2E_CONTEXT` | The kube context of the test cluster. Required. |
| `E2E_CHART_VERSION` | The version of the release chart, for example `0.7.0`. Required. |
| `E2E_CHART` | The chart reference. The default is `oci://ghcr.io/mohanraj00/charts/koodam`. |
| `E2E_IMAGE_TAG` | The tag of the images `ghcr.io/mohanraj00/koodam` and `ghcr.io/mohanraj00/koodam-workspace`. The default is `E2E_CHART_VERSION`. |

## Before the run

1. Check out the release tag, for example `v0.7.0`. The suite builds the `koodam` CLI and reads `test/e2e/testdata` from the checkout.
2. Install `go`, `helm`, `kubectl`, `ssh` and `ssh-keygen`.
3. Make sure that the cluster can pull from `ghcr.io` and `docker.io`. The fake model upstream uses the public image `docker.io/library/python:3.13-alpine`. The test Agents use public images from `docker.io`.
4. Make sure that the cluster has a default StorageClass. Each Workspace gets a PVC from it.
5. Set the kube context of the test cluster as the current context. The login needs permission to install the chart: CRDs, ClusterRoles, namespaces, Secrets and Deployments.

## Run the suite

1. Set the variables:

   ```sh
   export E2E_EXTERNAL=1
   export E2E_CONTEXT=<the kube context of the test cluster>
   export E2E_CHART_VERSION=<the release chart version>
   ```

2. Run the cloud specs:

   ```sh
   go test -tags=e2e ./test/e2e/ -v -timeout 40m -args -ginkgo.v -ginkgo.label-filter=cloud
   ```

3. Record the results in the template below.
4. Delete the cluster, and record the cost.

Do not use `make test-e2e` for the external mode. That target creates and deletes a kind cluster.

The suite stops before it changes the cluster in these conditions:

- The current kube context is not `E2E_CONTEXT`.
- The label filter is not `cloud`.
- `E2E_CHART_VERSION` is empty.

If the context check fails, the suite also does not uninstall the chart at the end.

The suite reaches the gateway with `kubectl port-forward`. It makes no LoadBalancer Service and no Ingress. At the end, it uninstalls the chart. The CRDs and the namespaces `koodam-system` and `koodam-e2e` stay until you delete the cluster.

## Results

- [2026-11-30, Civo, v0.7.0](results/cloud-test-civo-2026-11-30.md). Run 1 used v0.7.0 as released: 2 specs passed, check 2 failed because `~/.codex` had mode `2700` (#588), and check 3 was skipped. Run 2 used a local test change that was not committed. In run 2, checks 2 and 3 passed.

## Results template

Copy this template to the results file of the test. Do not write a cloud credential, an account ID, a gateway key or a token in the results file.

```markdown
# Public cloud test results

Date:
Koodam release (chart and image tag):
Provider and region:
Kubernetes version:

| Item | Result |
|---|---|
| Check 1: Agent run with a budget and a revoke | pass / fail |
| Check 2: Workspace with `koodam ssh` | pass / fail |
| Check 3: a second developer who gets a deny | pass / fail |
| Storage class (name and provisioner) | |
| ReadWriteMany (supported or not supported, and by which class) | |
| Load balancer (expected: none) | |
| Node architecture (amd64 or arm64) | |
| RBAC of the cloud login (cluster admin or a narrower role) | |
| CNI, and NetworkPolicy enforcement (yes or no) | |
| Cost (from the provider bill, with its date) | |

Notes:
```
