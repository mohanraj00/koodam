# Upload through the port-forward: test results

Date: 2026-11-30
Koodam release (chart): `0.7.0`
Provider: Civo
Kubernetes version: `v1.35.0+k3s1` (k3s), CNI Cilium
Clients: `koodam tunnel` with no rate limit option, and `kubectl` `v1.36.2`

This file is the record of the upload test in issue [#594](https://github.com/mohanraj00/koodam/issues/594). The test ran on a cluster that existed from 19:37Z to 20:46Z for a Workspace session test. That cluster was not the cluster of [cloud-test-civo-2026-11-30.md](cloud-test-civo-2026-11-30.md).

## Method

- Each test moved data through an SSH connection to a Workspace pod. The `ProxyCommand` of the SSH connection was `koodam tunnel`.
- An upload is data from the client to the pod. A download is data from the pod to the client.
- "Full rate" is a test with no rate limit.
- For the test of the Claude desktop app, a test helper in the `ProxyCommand` ran `koodam tunnel` and limited its stdin. The helper read 16 KiB at most, wrote it to the tunnel, and then waited for the time of that data at the set rate.
- The record does not say how the other tests with a rate limit set the rate.
- The comparison used `kubectl port-forward` to the same pod, with WebSocket and with SPDY (`KUBECTL_PORT_FORWARD_WEBSOCKETS=false`).

## Results

| Direction | Size | Rate | Runs | Result |
|---|---|---|---|---|
| Upload | 512 KiB or less | full rate | not recorded | pass |
| Upload | 1 MiB or more | full rate | not recorded | fail: the connection closes |
| Upload | 8 MiB | about 1 MB for each second | not recorded | pass |
| Upload | 20 MiB | about 1 MB for each second | not recorded | pass |
| Upload | 40 MiB | 2 MB for each second | 2 | 1 pass, 1 fail |
| Download | 20 MiB | full rate | not recorded | pass |

- `kubectl port-forward` failed in the same way as `koodam tunnel`, with WebSocket and with SPDY. It printed `error: lost connection to pod`.
- The sshd log in the pod showed `Connection closed by 127.0.0.1`.
- The Claude desktop app could not connect at the full rate. Its upload of the server program stopped with `ECONNRESET`. With the test helper at about 0.9 MB for each second in the `ProxyCommand`, the app connected and ran commands.

## Limits of this record

- The test kept no raw log. Issue #594 has the first record of these values, and this file copies them.
- The number of runs is known only for the test of 40 MiB.
- The region and the node size were not recorded.
- The values come from 1 cluster on 1 day. A different cluster can have a different limit.
- The test ran before `koodam tunnel` had `--max-upload-rate`. No test on this cluster used that flag. The value `900K` in the docs is 921,600 bytes for each second. It is near the helper rate that let the desktop app connect, and it is less than the rate of about 1 MB for each second that passed.
- The cause is not known.
