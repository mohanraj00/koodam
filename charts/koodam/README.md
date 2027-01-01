# Koodam Helm chart

This chart installs the Koodam controller, the CRDs and the conversion webhook of the CRDs. The controller uses a LiteLLM gateway. The chart has 2 gateway modes:

- `existing`: the controller uses a LiteLLM gateway that you install.
- `bundled`: the chart also installs LiteLLM and PostgreSQL.

## What the chart installs

- If `conversion.enabled` is true: the 7 core CRDs, and the conversion webhook (a Deployment with 2 replicas, a Service, a ServiceAccount with no token, a PodDisruptionBudget and a NetworkPolicy). If you give no certificate, the chart also makes the Secret `<fullname>-conversion-tls`.
- The controller Deployment and its ServiceAccount.
- The `manager-role` ClusterRole: the rules that the reconciler needs.
- The `agent-ceiling` ClusterRole: the most that a run Role can grant.
- The leader election Role, in the release namespace.
- If `metrics.enabled` is true: the metrics Service and the metrics-auth ClusterRole.
- If `metrics.serviceMonitor.enabled` is true: a `ServiceMonitor` for the metrics Service. It needs the Prometheus Operator CRDs.
- If `gateway.mode` is `bundled`: the LiteLLM Deployment, ConfigMap and Service (port 4000), and the PostgreSQL Deployment and Service. If you do not give a password Secret, the chart also makes the PostgreSQL password Secret.

## Install with an existing gateway

1. Install LiteLLM with a database. The controller makes a key for each Agent and reads the spend. These operations need the LiteLLM database.
2. Make sure that the LiteLLM config has the model alias that your Agents use. The sample Agent uses `local-agent`. Refer to `values-ollama.yaml` for a local Ollama model.
3. Make the namespace:

   ```sh
   kubectl create namespace koodam-system
   ```

4. Make the Secret with the LiteLLM master key. The command makes a random key and gives it to `kubectl` on stdin. Thus the key is not in your shell history, and no key file stays on the disk:

   ```sh
   printf 'sk-%s' "$(openssl rand -hex 32)" | kubectl -n koodam-system \
     create secret generic koodam-gateway --from-file=master-key=/dev/stdin
   ```

   Do not use `echo` for the key. `echo` adds a newline at the end, and the newline goes into the Secret. Then LiteLLM refuses each key with `401 token_not_found_in_db`.

5. Install the chart. Set the gateway address in `gateway.url`. The existing mode has no default address. If `gateway.url` is empty, the install fails. `values-ollama.yaml` sets the address:

   ```sh
   helm install koodam charts/koodam -n koodam-system \
     -f charts/koodam/values-ollama.yaml
   ```

   Without `values-ollama.yaml`, add `--set gateway.url=<address>`.

6. Apply the sample Agent and examine its status:

   ```sh
   kubectl apply -f config/samples/core_v1beta1_agent.yaml
   kubectl get agent fix-tests -o jsonpath='{.status.phase}'
   ```

## Install with the bundled gateway

1. Make the namespace and the master key Secret, as in steps 3 and 4 above. The master key must start with `sk-`.
2. Install the chart with `values-bundled.yaml`:

   ```sh
   helm install koodam charts/koodam -n koodam-system \
     -f charts/koodam/values-bundled.yaml
   ```

3. Set the `model` of your Agent to `mock-1`, or add your models to `gateway.bundled.litellm.modelList`.

### The pinned images

The chart pins the LiteLLM and PostgreSQL images by tag and digest. A tag can move to a different image, and a digest cannot.

Do not use LiteLLM v1.107.0 or the tags `latest`, `main-latest` and `main-stable`. On 2026-10-21, Wiz reported that these images steal credentials.

If you ran one of these images, do these steps in this order:

1. Stop the LiteLLM pod. Install the chart again with the pinned image. A bad pod that runs can read the new keys.
2. Revoke the upstream provider keys in the provider console. Then make new keys and put them in your Secret.
3. Change the master key and the PostgreSQL password.
4. The LiteLLM database holds the virtual keys of the Agents and the Workspaces. Delete the running Agents and the Workspaces, or block their keys in LiteLLM.
5. Look at the usage logs of each provider for calls that you did not make.

If you set a different image, use a tag and a digest. A digest pins the bytes, but it does not show that the image is safe. Get the digest from a release that you trust, then run `docker buildx imagetools inspect IMAGE:TAG` and compare.

### Upstream provider keys

A real model needs an upstream key, for example `ANTHROPIC_API_KEY` or `OPENAI_API_KEY`. Put the key in a Secret that you make. The chart gives the key to LiteLLM as an env variable with `secretKeyRef`. The chart does not make or read this Secret.

1. Make the Secret. `read -rs` reads the key and does not show it. Type or paste the key, then push Enter:

   ```sh
   read -rs KEY
   printf %s "$KEY" | kubectl -n koodam-system create secret generic upstream-keys \
     --from-file=anthropic=/dev/stdin
   unset KEY
   ```

   The key goes to `kubectl` on stdin. Thus the key is not in the shell history or the process list. Do not use `--from-literal` for a key, because the key then goes into the shell history and the process list.

2. Add the env variables and the models to a values file, for example `upstream.yaml`:

   ```yaml
   gateway:
     bundled:
       litellm:
         extraEnvFromSecrets:
         - name: ANTHROPIC_API_KEY
           secretName: upstream-keys
           secretKey: anthropic
         modelList:
         - model_name: claude
           litellm_params:
             model: anthropic/claude-sonnet-4-5
             api_key: os.environ/ANTHROPIC_API_KEY
   ```

3. Install the chart with `-f charts/koodam/values-bundled.yaml -f upstream.yaml`.

Do not put a key value in `modelList`. Helm writes `modelList` into a ConfigMap and the release values. Use `os.environ/<NAME>` for each `api_key`.

Each item of `extraEnvFromSecrets` needs `name`, `secretName` and `secretKey`. The chart has no field for a literal value. The `name` must not be `LITELLM_MASTER_KEY`, `POSTGRES_PASSWORD` or `DATABASE_URL`, because the chart sets these variables. It must also not be a variable with which the gateway can keep the body of a model call ([docs/records.md](../../docs/records.md#the-settings-that-can-store-a-body)). If you change a key in the Secret, restart LiteLLM with `kubectl rollout restart deployment/<fullname>-litellm`.

### Other bundled settings

The controller uses the bundled LiteLLM Service `<fullname>-litellm`. LiteLLM and the controller read the same master key Secret.

The mock model `mock-1` is off by default. If `gateway.bundled.mock.enabled` is true, LiteLLM answers `mock-1` itself with `mock_response`. The model has a cost per token, so the spend of a key is more than zero. Use it for tests only.

The PostgreSQL password:

- If `gateway.bundled.postgres.passwordSecret.name` is empty, the chart makes the Secret `<fullname>-postgres` with a random password. On upgrade, the chart keeps the password. The chart does not print the password.
- Else, make the Secret before the install. Use only URL-safe characters, because LiteLLM puts the password in the database URL.

The PostgreSQL data is in an `emptyDir` by default. If the pod stops, the keys and the spend are lost. For data that stays, set `gateway.bundled.postgres.persistence.enabled` to `true`. `helm uninstall` deletes the PVC and the chart-made Secret.

Licenses: LiteLLM uses the MIT License. PostgreSQL uses the PostgreSQL License.

## The CRDs and the conversion webhook

The CRDs have 2 versions: `v1beta1` is the storage version, and `v1alpha1` is deprecated. The API server calls the conversion webhook to convert an Agent, a Workspace or a TestKey between the 2 versions. The 4 other core kinds and the 3 App kinds have the same schema in the 2 versions, so the API server converts them with no webhook.

- The CRDs are chart templates. `helm upgrade` changes them, and `helm uninstall` keeps them.
- **Upgrade from a release before v0.7.0:** do the CRD adoption step of [docs/upgrade.md](../../docs/upgrade.md) before `helm upgrade`. If you do not, the chart refuses the upgrade.
- **Second install in a cluster:** set `conversion.enabled` to `false`. A cluster has the CRDs and the webhook one time.
- **Before `helm uninstall`:** the CRDs stay and they name the webhook Service. If the webhook is not there, the API server fails each request that needs a conversion. Delete the 7 core CRDs after the uninstall, or install a release again.

The webhook has no API token and no RBAC rule. If it is not ready, a request for an Agent, a Workspace or a TestKey in a version that is not the stored version fails, and no object changes.

**The clients of the webhook:** in the default configuration, the API server gives no client certificate to a conversion webhook. Thus the webhook cannot identify its client, and it converts the objects of each request that it gets. It holds no data and it has no API access.

- To permit only the API server, set `conversion.networkPolicy.from` to the address range of the control plane. The default permits each source, because the API server is not a pod on many clusters.
- The server has a time limit for each part of a request, and a cap on the conversion requests in progress. A request over the cap gets HTTP 429, and the API server tries again.

### The webhook certificate

- **Default:** the chart makes a CA and a certificate for 10 years, and keeps them in the Secret `<fullname>-conversion-tls`. To make a new certificate, delete the Secret and run `helm upgrade`.
- **`conversion.tls.existingSecret`:** you give a Secret with `tls.crt` and `tls.key`, and the CA in `conversion.tls.caBundle`. Use this or cert-manager with a tool that renders the chart with no cluster access, because such a render makes a new certificate each time.
- **`conversion.tls.certManager.enabled`:** cert-manager makes the certificate and puts its CA in the CRDs.

## The controller image

The controller image is `ghcr.io/mohanraj00/koodam`. If `image.tag` is empty, the chart uses the chart `appVersion` as the tag. To use an image that you build, set `image.repository` and `image.tag`:

```sh
make docker-build IMG=<image>:<tag>
helm install koodam charts/koodam -n koodam-system -f charts/koodam/values-bundled.yaml \
  --set image.repository=<image> --set image.tag=<tag>
```

## The workspace image

A Workspace with no `spec.image` uses the image in `workspace.image`. The default is `ghcr.io/mohanraj00/koodam-workspace`. If `workspace.image.tag` is empty, the chart uses the chart `appVersion` as the tag. Then the controller image and the workspace image are on the same release. If the tag starts with `sha256:`, the chart uses it as a digest: `<repository>@<digest>`. The chart always passes this image to the controller with the flag `--workspace-image`.

If you set `image.tag`, also set `workspace.image.tag` to the same release:

```sh
helm install koodam charts/koodam -n koodam-system -f charts/koodam/values-bundled.yaml \
  --set image.tag=<tag> --set workspace.image.tag=<tag>
```

## The Nookku data image

The nookku plugin of a harness needs the Nookku data image ([docs/nookku-preset.md](../../docs/nookku-preset.md)). The image job pushes `ghcr.io/mohanraj00/koodam-nookku` on each release tag, and the job summary shows its digest. Set `nookku.image` to the reference with this digest. The chart then passes it to the controller with the flag `--nookku-image`:

```sh
helm install koodam charts/koodam -n koodam-system -f charts/koodam/values-bundled.yaml \
  --set nookku.image=ghcr.io/mohanraj00/koodam-nookku@sha256:<digest>
```

The reference must end with `@sha256:` and 64 lower-case hex characters. If not, the chart fails. The default is empty. Then the chart passes no flag, and a harness with the nookku plugin gets no Nookku files.

## Workspace NetworkPolicy

The chart adds the policy in each namespace in `workspace.networkPolicy.namespaces`. Use a CNI
that enforces NetworkPolicy. By default, the policy blocks direct connections from other pods
to the Workspace SSH port.

If a pod needs direct SSH access, set `workspace.networkPolicy.sshFrom` before you upgrade.
The policy permits TCP port 2222 from the peers in that list. This example permits pods with
the label `app: bastion` in the `access` namespace.

```yaml
workspace:
  networkPolicy:
    sshFrom:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: access
      podSelector:
        matchLabels:
          app: bastion
```

`koodam ssh` and `kubectl port-forward` use the Kubernetes port-forward API. The kubelet
connects in the pod network namespace. These connections work with an empty `sshFrom` list.

## Values

| Value | Default | Description |
| --- | --- | --- |
| `image.repository`, `image.tag` | `ghcr.io/mohanraj00/koodam`, empty | The controller image. If the tag is empty, the chart uses the chart `appVersion`. |
| `workspace.image.repository`, `workspace.image.tag` | `ghcr.io/mohanraj00/koodam-workspace`, empty | The image for a Workspace with no `spec.image`. If the tag is empty, the chart uses the chart `appVersion`. |
| `nookku.image` | empty | The Nookku data image, with a digest. If it is set, the chart passes `--nookku-image`. See [The Nookku data image](#the-nookku-data-image). |
| `workspace.networkPolicy.namespaces` | empty | The namespaces that get a NetworkPolicy for the Workspace pods. With `egressProxy.enabled`, the policy is default-deny egress, and the Agent pods get one too. See [The Workspace network](../../docs/profiles.md#the-workspace-network). |
| `workspace.networkPolicy.sshFrom` | `[]` | The list of peers (`NetworkPolicyPeer`) that can connect to TCP port 2222. An empty list gives the policy no ingress rules. |
| `workspace.networkPolicy.dns.namespace`, `.podLabels` | `kube-system`, `k8s-app: kube-dns` | The DNS pods that the Workspace pods can reach on port 53. |
| `workspace.networkPolicy.publicInternet` | `true` | If `true`, the Workspace pods can reach each public address. |
| `workspace.networkPolicy.publicInternetPorts` | TCP 443, 80, 22 | The ports of the public internet rule. An empty list permits all ports. |
| `workspace.networkPolicy.blockedCIDRs` | empty | More ranges that the public internet rule blocks, for example a public API server address. |
| `workspace.networkPolicy.extraEgress` | empty | More egress rules (`NetworkPolicyEgressRule`). They stay with the egress proxy. |
| `gateway.mode` | `existing` | `existing` or `bundled`. |
| `gateway.url` | empty | The LiteLLM admin address for the controller. The existing mode needs it. The bundled mode ignores it. |
| `gateway.agentUrl` | empty | The gateway address for the agent pods. If empty, the pods use `gateway.url`. |
| `gateway.masterKeySecret.name`, `.key` | `koodam-gateway`, `master-key` | The Secret with the master key. |
| `gateway.bundled.litellm.image` | `ghcr.io/berriai/litellm-database:v1.104.2@sha256:5a9ff0fd7177372f2ccd8949cb121f67e281f4d13d026af51f9c096c0626f50a` | The LiteLLM image. |
| `gateway.models` | `[]` | The model registry of an existing gateway: `model_name`, `version`, `namespaces`, `retireAfter` and `download`. See [The model registry](../../docs/gateway.md#the-model-registry). |
| `gateway.bundled.litellm.modelList` | `[]` | The LiteLLM `model_list`. An item can have the registry keys `version`, `namespaces`, `retireAfter` and `download`. |
| `modelFiles.enabled` | `false` | Serve the files of the registry items with a `download` key, and a signed manifest for each namespace. See [Downloadable model files](../../docs/gateway.md#downloadable-model-files). |
| `modelFiles.signingKeySecret.name`, `.key` | empty, `signing-key.pem` | The Secret with the Ed25519 signing key, PKCS #8 PEM. You make it. |
| `modelFiles.volume` | `{}` | The volume with each file at `sha256/<hex digest>`. |
| `modelFiles.manifestValidity` | `24h` | The longest validity of a manifest, from `1s` to `720h`. |
| `gateway.bundled.litellm.extraEnvFromSecrets` | `[]` | The env variables for the upstream keys. Each item has `name`, `secretName` and `secretKey`. |
| `gateway.bundled.litellm.batchWriteSeconds` | `1` | The LiteLLM `proxy_batch_write_at`. |
| `gateway.bundled.mock.enabled` | `false` | Add the mock model `mock-1`. |
| `gateway.bundled.callerKeys.providers` | `[]` | The providers that accept the key of a caller: `name`, `api`, `url` and `allowHTTP`. See [A provider key of the caller](../../docs/gateway.md#a-provider-key-of-the-caller). |
| `gateway.bundled.callerKeys.routes` | `[]` | The model routes that accept the key of a caller: `model` and `provider`. With no route, the chart installs no relay. |
| `gateway.bundled.callerKeys.resources` | See [values.yaml](values.yaml). | The resources of the relay. |
| `gateway.bundled.guard.enabled` | `false` | Add the guard hook for instructions in untrusted content. See [Gateway guard](../../docs/gateway-guard.md). |
| `gateway.bundled.guard.action` | `record` | `record`, `mark` or `block`. |
| `gateway.bundled.guard.sources` | `[toolResult, document]` | The sources that the guard examines. |
| `gateway.bundled.guard.maxBytes` | `65536` | The guard examines at most this count of bytes of each block. |
| `gateway.bundled.networkPolicy.extraFrom` | `[]` | More sources that can connect to the bundled gateway, as `NetworkPolicyPeer` items. See [The network access to the bundled gateway](../../docs/gateway.md#the-network-access-to-the-bundled-gateway). |
| `gateway.bundled.postgres.image` | `docker.io/library/postgres:16-alpine@sha256:721873c34ceb9f8d8fc265984940dc982404c105f19ad51be9fdc5970a6080ea` | The PostgreSQL image. |
| `gateway.bundled.postgres.passwordSecret.name`, `.key` | empty, `password` | The Secret with the database password. If empty, the chart makes it. |
| `gateway.bundled.postgres.persistence.enabled` | `false` | Use a PVC, not an `emptyDir`. |
| `egressProxy.enabled` | `false` | Send the egress of the Agent and Workspace pods through the egress proxy, with a span for each call. See [Traced egress](../../docs/traced-egress.md). |
| `egressProxy.clusterIP` | empty | A free IPv4 ClusterIP in the Service range. The pods use it as their DNS server and their proxy. It is necessary if `enabled` is `true`. |
| `egressProxy.port` | `3128` | The proxy port, for CONNECT, the explicit proxy and the `/llm` route to the gateway. |
| `egressProxy.startGuard.enabled` | `true` | Start the containers of an App or evidence gate pod, and of an Agent or Workspace pod in `workspace.networkPolicy.namespaces`, only after the egress part of its NetworkPolicy is active. Each pod start takes 2 seconds or more longer. With a network plugin that does not enforce NetworkPolicy, the pods do not start. If it is `false`, the containers start with no wait for the policy. See [The start guard](../../docs/traced-egress.md#the-start-guard). |
| `egressProxy.totalsPort` | `8082` | The private port where the controller reads the egress bytes of a run. It must not be `8081`, `8083` or `8084`. The Service does not have it. The proxy NetworkPolicy permits only the controller pods to it. See [Egress bytes](../../docs/spend-budgets.md#egress-bytes). |
| `egressProxy.httpPorts`, `.connectPorts` | `["80"]`, `["443"]` | The permitted ports for plain HTTP and for CONNECT. Each list must have items. |
| `egressProxy.maxConnectionsPerNamespace` | `256` | The limit of the open connections from the pods of one namespace, on each listener of a proxy pod. A listener accepts 1024 connections in total. See [The connection limits](../../docs/traced-egress.md#the-connection-limits). |
| `egressProxy.maxLife` | `24h` | The time limit of a tunnel and of a plain HTTP call, also while bytes move. It does not apply to a model call to the gateway. |
| `egressProxy.dns.clusterDNS`, `.clusterDomain` | `kube-dns.kube-system.svc.cluster.local:53`, `cluster.local` | The proxy sends a name in `clusterDomain` to `clusterDNS`, and answers each other name with `clusterIP`. |
| `egressProxy.replicas` | `2` | The number of proxy pods. For a run of a SpendBudget with `egressBytesPerRun`, each pod applies the egress byte cap of the run divided by this number. Change the number only with the chart. |
| `egressProxy.resources` | 50m and 64Mi requests, 1 CPU and 256Mi limits | The resources of a proxy pod. |
| `egressProxy.affinity` | empty | The affinity of the proxy pods. The top-level `affinity` does not apply to the proxy pods. |
| `egressProxy.topologySpreadConstraints` | 1 item: `maxSkew: 1`, `topologyKey: kubernetes.io/hostname`, `whenUnsatisfiable: ScheduleAnyway` | Spread the proxy pods across the nodes. All the pods can start on 1 node. If an item has no `labelSelector`, the chart adds the labels of the proxy pods of the release. Set `[]` for no spread. |
| `egressProxy.podDisruptionBudget.enabled`, `.maxUnavailable` | `true`, `1` | Add a PodDisruptionBudget for the proxy pods. `maxUnavailable` is a number or a percentage. Set `enabled: false` for no PodDisruptionBudget. |
| `egressProxy.networkPolicy.enabled` | `true` | Add a NetworkPolicy for the proxy pods. They can send only to the DNS pods, the bundled gateway, the API server and the public internet on the permitted ports. |
| `egressProxy.networkPolicy.apiServer` | empty | The egress rules (`NetworkPolicyEgressRule`) to the API server endpoint addresses, for the pod watch of the proxy and for the Agent and Workspace pods. They are necessary if `networkPolicy.enabled` is `true`. |
| `egressProxy.networkPolicy.extraEgress` | empty | More egress rules for the proxy pods, for example for a gateway at a private address. |
| `apps.apiServerEgress` | `[]` | Egress rules (`NetworkPolicyEgressRule`) to the API server endpoints for AppVersions with `template.rules`. A list with rules needs `apps.enabled`, `egressProxy.enabled` and `apps.sharedResources`. It also permits `template.rules` in the namespaces the manager watches: the release namespace and `zone.namespaces`, or each namespace if `zone.namespaces` is empty. Each peer must be an `ipBlock` with one address, and each rule needs a port. |
| `apps.protectedRecords` | `[]` | The Apps, as `namespace/name`, whose records in the claim check, the egress proxy and the manager have no identifying field. The log of the gateway does not change. See [Protected records](../../docs/protected-records.md). |
| `apps.anonymous` | `[]` | The Apps that get requests with no claim, each with `app` (`namespace/name`), `maxBodyBytes`, `requestsPerSecond` and an optional `burst`. Each other App keeps the claim check. The list needs `apps.claimCheck.issuer`. See [An App with no claim check](../../docs/anonymous-apps.md). |
| `keyGrace` | `1m` | The time that the controller adds to `deadlineSeconds` for the key TTL. |
| `jobTTLSeconds` | `86400` | The time in seconds that Kubernetes keeps a run Job and its pods (and the log) after the Job ends. The value must be from `60` to `2147483647`. |
| `leaderElection` | `true` | Use leader election. |
| `conversion.enabled` | `true` | Install the 7 core CRDs and their conversion webhook. Set `false` in the second install of a cluster. |
| `conversion.replicas` | `2` | The replicas of the webhook. With 2 or more, the chart adds a PodDisruptionBudget. |
| `conversion.resources` | see `values.yaml` | The resources of the webhook container. |
| `conversion.networkPolicy.enabled` | `true` | Add a NetworkPolicy that permits ingress only on the webhook port and permits no egress. |
| `conversion.networkPolicy.from` | `[]` | The peers (`NetworkPolicyPeer`) that can connect to the webhook port. An empty list permits each source, because the API server is not a pod on many clusters. Set the address range of the control plane to permit only the API server. |
| `conversion.tls.existingSecret` | empty | A Secret with `tls.crt` and `tls.key` for the webhook. It needs `conversion.tls.caBundle`. |
| `conversion.tls.caBundle` | empty | The CA certificate of the existing Secret, in PEM, with base64 encoding. |
| `conversion.tls.certManager.enabled` | `false` | Use cert-manager for the certificate and for the CA in the CRDs. |
| `conversion.tls.certManager.issuerRef` | empty name | The issuer of the certificate. With no name, the chart makes a self-signed Issuer. |
| `metrics.enabled` | `false` | Add the HTTPS metrics endpoint and its RBAC. |
| `metrics.serviceMonitor.enabled` | `false` | Add a `ServiceMonitor` for the metrics Service. It needs `metrics.enabled`. [docs/metrics.md](../../docs/metrics.md#servicemonitor) has the RBAC for Prometheus. |
| `metrics.serviceMonitor.labels` | empty | More labels for the `ServiceMonitor`, for the selector of your Prometheus. |
| `metrics.serviceMonitor.interval` | empty | The scrape interval. Empty uses the Prometheus default. |
| `metrics.serviceMonitor.tlsConfig` | `insecureSkipVerify: true` | The TLS config of the scrape. The chart endpoint uses a self-signed certificate. |

## Keep the chart in sync

Do not edit `files/` by hand. These are copies of the generated files in `config/`. After you change the API or an RBAC marker, run:

```sh
make helm-sync
```

CI runs `make helm-check`. The check fails if the chart is not in sync with `config/`. Then it lints and renders the chart.
