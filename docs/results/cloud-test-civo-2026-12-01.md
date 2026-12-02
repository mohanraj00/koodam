# Public cloud test results

Date: 2026-12-01
Koodam release (chart and image tag): chart `0.7.1`, images `0.7.1` (tag `v0.7.1`)
Provider and region: Civo, NYC1
Kubernetes version: `v1.35.0+k3s1` (k3s), 2 nodes of `g4s.kube.large` (4 cores, 8 GB)

This test was a long Workspace session, not a run of the e2e suite. A coding agent session ran in a Workspace pod for 14.5 hours. It made, tested and committed its changes in the pod, and it opened and merged 2 pull requests in another repository.

| Item | Result |
|---|---|
| Check 1: Agent run with a budget and a revoke | not run |
| Check 2: Workspace with `koodam ssh` | pass: `koodam ssh setup`, `koodam ssh test` and a desktop SSH client connected through `koodam tunnel` |
| Check 3: a second developer who gets a deny | not run |
| Storage class (name and provisioner) | `civo-volume`; the home PVC of 20Gi was `Bound` |
| ReadWriteMany (supported or not supported, and by which class) | Not tested. Koodam needs only ReadWriteOnce. |
| Load balancer (expected: none) | None. No Service of type LoadBalancer. The only app of the cluster was metrics-server. |
| Node architecture (amd64 or arm64) | amd64. The harness installer used the `x86_64` Linux musl build. |
| RBAC of the cloud login (cluster admin or a narrower role) | Not recorded |
| CNI, and NetworkPolicy enforcement (yes or no) | Cilium. The NetworkPolicies of the chart were present. This session did not test the enforcement directly. The test of 2026-11-30 on the same provider found yes. |
| 20 MiB upload through `koodam tunnel` at the full rate (pass, or fail and the `--max-upload-rate` value that passes) | Not tested at the full rate. With `--max-upload-rate 900K`, the session had 0 tunnel drops. |
| Cost (from the provider bill, with its date) | Bill (2026-12-02): $2.07 in total, VAT $0.00. The 2 Large nodes were billed for 17 hours, at $1.011908 each. The 20 GB volume was billed for 16 hours, at $0.047680. The cluster time was 16.0 hours. Estimate: $1.94 for 16.0 hours at $0.121 an hour for 2 nodes, plus the volume. The cost was below the spend cap of $20 for this test. |

Notes:

- The cluster `koodam-nk` ran from 2026-12-01 21:30 UTC to 2026-12-02 13:31 UTC, 16.0 hours. The session in the pod ran from 22:40 UTC to 13:07 UTC.
- Session: 0 disconnects, 0 tunnel drops at `--max-upload-rate 900K`, and 1 egress refusal. The refused host was the log storage host of a CI service (`*.blob.core.windows.net`). The session read a CI job log with `gh run view --log`. The Profile did not allow that host, so the refusal is correct.
- The sshd log showed many short `Connection closed` lines from one address in the cluster. These come from the probe, not from a session drop.
- The chart creates NetworkPolicies, a Role and a RoleBinding in the Workspace namespace. Thus create that namespace before `helm install`.
- Teardown: after the cluster delete, the provider lists for kubernetes, volume, loadbalancer and instance were empty. The firewall of the cluster was removed.
- The session used the harness logins of `koodam login`, not the fake model upstream of the e2e suite.

Defects that this test found:

| Issue | Title | State |
|---|---|---|
| [#616](https://github.com/mohanraj00/koodam/issues/616) | Chart: the controller does not start with egressProxy.enabled and apps.enabled false | closed in v0.7.2 |
| [#618](https://github.com/mohanraj00/koodam/issues/618) | Bundled gateway: LiteLLM migration fails when Postgres is in its first init | closed in v0.7.2 |
| [#619](https://github.com/mohanraj00/koodam/issues/619) | Workspace docs: give the egress hosts of the harness install, and the EOF symptom | closed in v0.7.2 |
| [#620](https://github.com/mohanraj00/koodam/issues/620) | Workspace image: no curl, python3 or make, and no way to install them without root | open, v0.8 |
| [#625](https://github.com/mohanraj00/koodam/issues/625) | Workspace docs: give the steps to set the git identity in the pod | closed in v0.7.2 |
