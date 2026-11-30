# Public cloud test results

Date: 2026-11-30
Koodam release (chart and image tag): chart `0.7.0`, images `0.7.0` (tag `v0.7.0`, commit `bd258d0`)
Provider and region: Civo, NYC1
Kubernetes version: `v1.35.0+k3s1` (k3s), 2 nodes of `g4s.kube.large` (4 cores, 8 GB)

| Item | Result |
|---|---|
| Check 1: Agent run with a budget and a revoke | pass (run 1) |
| Check 2: Workspace with `koodam ssh` | fail in run 1 ([#588](https://github.com/mohanraj00/koodam/issues/588)); pass in run 2 with a local test change |
| Check 3: a second developer who gets a deny | skipped in run 1; pass in run 2 with a local test change |
| Storage class (name and provisioner) | `civo-volume` (default), `csi.civo.com`, `WaitForFirstConsumer`, volume expansion on |
| ReadWriteMany (supported or not supported, and by which class) | Not supported. The only class is `civo-volume`, a block volume (ReadWriteOnce). Koodam needs only ReadWriteOnce. |
| Load balancer (expected: none) | None. No Service of type LoadBalancer. The Traefik app was not installed. |
| Node architecture (amd64 or arm64) | amd64. Alpine Linux 3.23, kernel 6.18, containerd 2.1.5 |
| RBAC of the cloud login (cluster admin or a narrower role) | Cluster admin (`system:masters`, client certificate) |
| CNI, and NetworkPolicy enforcement (yes or no) | Cilium 1.18.17. Yes: Cilium enforces NetworkPolicy. |
| Cost (from the provider bill, with its date) | Estimate: about $0.05 for 22 minutes at $0.121 an hour for 2 nodes, and less than $0.01 for the volumes. The bill amount is not available yet. |

Notes:

- The cluster ran from 19:00:48Z to 19:22:26Z. After the delete, the provider listed no cluster, no volume, no load balancer and no instance in the region.
- Run 1 (19:10Z) used the v0.7.0 checkout with no change, on a new cluster. The 2 specs of check 1 passed. The Workspace spec "keeps the tmux session after an SSH disconnect" failed at `test/e2e/workspace_test.go:189`. The SSH connection through `koodam tunnel` worked. The check expects mode `700` on `~/.codex`, but the mode was `2700`. The volume applies `fsGroup`, so the home folder has the setgid bit, and `chmod 700` keeps that bit on a folder. The login stays private: the group and other bits are `0`, and `auth.json` has mode `600`. kind local-path volumes do not apply `fsGroup`. Issue [#588](https://github.com/mohanraj00/koodam/issues/588) has the evidence and the change.
- Run 2 (19:18Z) used one local test change, which was not committed: the check at line 189 accepted `700` or `2700`. Both Workspace specs passed. The first Agent spec failed at once with `agents.core.koodam.dev "normal" already exists`, because the Agents of run 1 stay in `koodam-e2e`. Issue [#589](https://github.com/mohanraj00/koodam/issues/589) has this.
- Differences from kind: the volume applies `fsGroup` (#588); the images come from the release registry, not from `kind load`; the nodes are amd64.
- The run used the fake model upstream of the e2e suite. It made no paid model call.
