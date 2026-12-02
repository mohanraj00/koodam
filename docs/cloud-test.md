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
- The namespace `koodam-e2e` has Agents. The message gives their names.

If one of these checks fails, the suite also does not uninstall the chart at the end.

The suite reaches the gateway with `kubectl port-forward`. It makes no LoadBalancer Service and no Ingress.

Each Agent that the suite makes has the label `e2e.koodam.dev/run`. Its value is a random run ID, one for each run. At the end, the suite deletes the Agents with the run ID of the run, after the specs collect their evidence. It does not delete an Agent with a different run ID or with no run ID. Then it uninstalls the chart. Thus you can run the suite again on the same cluster. The CRDs and the namespaces `koodam-system` and `koodam-e2e` stay until you delete the cluster.

If the suite cannot delete the Agents of the run, it fails, gives the run ID and does not uninstall the chart. The controller must stay, because it removes the finalizer of each Agent. Before the next run, delete these Agents, and then uninstall the chart:

```sh
kubectl -n koodam-e2e delete agents -l e2e.koodam.dev/run=<the run ID>
helm uninstall koodam -n koodam-system
```

If a run stops before the end, for example after an interrupt, its Agents stay. The next run then stops before it changes the cluster. Read the names in the message, and delete the Agents that you do not need.

## The upload limit of the port-forward

On some clusters, the port-forward of the Kubernetes API closes when the upload to the pod is fast. The test of 2026-11-30 found this on a k3s cluster (`v1.35.0+k3s1`, Cilium) on Civo. [results/tunnel-upload-civo-2026-11-30.md](results/tunnel-upload-civo-2026-11-30.md) has the results and the limits of the record. The kind clusters of CI do not show it.

The symptom:

- `kubectl port-forward` prints `error: lost connection to pod`.
- An SSH client through `koodam tunnel` stops with `ECONNRESET` or `Connection reset`. The Claude desktop app cannot connect, because it uploads a server program at the full rate.
- The sshd log in the pod shows `Connection closed by 127.0.0.1`.

The limit on that cluster, for data from the client to the pod:

| Upload | Result |
|---|---|
| 512 KiB or less, full rate | pass |
| 1 MiB or more, full rate | The connection closes. |
| 8 MiB and 20 MiB at about 1 MB for each second | pass |
| 40 MiB at 2 MB for each second | 1 of 2 runs fails. |
| 20 MiB download, full rate | pass |

`kubectl port-forward` fails in the same way with WebSocket and with SPDY. Thus the cause is in the port-forward path of the cluster, not in sshd and not in `koodam tunnel`. The cause is not known. One possible cause is the tunnel between the k3s server and the k3s agent, but the test did not prove this.

To test a cluster, upload 20 MiB through the tunnel at the full rate:

```sh
head -c 20971520 /dev/urandom | ssh koodam-main.dev-sample 'cat > /dev/null'
```

If the command fails, limit the upload rate of the tunnel. `koodam tunnel --max-upload-rate RATE` limits the data from the client to the pod. `RATE` is a number of bytes for each second, with an optional suffix `K`, `M` or `G` (powers of 1024). The download has no limit. On the cluster of the test, a limit of about 0.9 MB for each second let the Claude desktop app connect. `900K` is near that rate. No test on that cluster used the flag. To set it, run `koodam ssh setup` with the flag. The command writes the flag into the `ProxyCommand` of the host entry:

```sh
koodam ssh setup main -n dev-sample --max-upload-rate 900K
```

Then do the upload test again. Record the result in the results file.

The spec "uploads data through koodam tunnel with an upload rate limit" in `test/e2e/workspace_test.go` runs on kind. It shows that `koodam ssh setup` writes the limit, and that the tunnel with the limit moves all the data at the set rate. It does not show the drop.

## Results

- [2026-11-30, Civo, v0.7.0](results/cloud-test-civo-2026-11-30.md). Run 1 used v0.7.0 as released: 2 specs passed, check 2 failed because `~/.codex` had mode `2700` (#588), and check 3 was skipped. Run 2 used a local test change that was not committed. In run 2, checks 2 and 3 passed.
- [2026-12-01, Civo, v0.7.1](results/cloud-test-civo-2026-12-01.md). A Workspace session of 14.5 hours in one pod, with `--max-upload-rate 900K`. Check 2 passed, with 0 disconnects and 0 tunnel drops. Checks 1 and 3 were not run. The test found #616, #618, #619, #620 and #625.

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
| 20 MiB upload through `koodam tunnel` at the full rate (pass, or fail and the `--max-upload-rate` value that passes) | |
| Cost (from the provider bill, with its date) | |

Notes:
```
