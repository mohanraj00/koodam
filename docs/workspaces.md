# Workspaces

Release: v0.7.1.

A Workspace is a long-lived pod for 1 developer. You connect to it with SSH, and you run the harnesses in `tmux`. A session stays after a disconnect.

For each Workspace, the controller makes these objects:

- A StatefulSet with 1 pod, `<workspace>-0`. The pod runs sshd as the user `dev` (uid 1000) on port 2222. The pod passes the Pod Security `restricted` profile.
- A PVC for the home `/home/dev`, with the name `home-<workspace>-0`. The size is `spec.storage`.
- The Secret `<workspace>-ssh-host` with the SSH host key, and the ConfigMap `<workspace>-ssh` with the `authorized_keys`.
- The Secret `<workspace>-gateway`, only if the Workspace has `spec.gateway`.

The pod has no public port. `koodam tunnel` connects SSH to port 2222 through the Kubernetes API, with your kube context and your RBAC. [images/workspace/README.md](../images/workspace/README.md) has the full pod contract.

## Before you start

- **Make the namespace.** This guide uses the namespace `dev-sample` of the [quick start](quickstart.md#3-run-1-agent). If it does not exist, make it:

  ```sh
  kubectl create namespace dev-sample
  ```

- **Bind the namespace to a Profile.** The controller runs a Workspace only in a namespace that a Profile binds. If not, the Workspace stays `Pending`, and the condition `ProfileBound` is `False`. A cluster admin applies a Profile that permits `dev-sample`:

  ```sh
  kubectl apply -f - <<'EOF'
  apiVersion: core.koodam.dev/v1beta1
  kind: Profile
  metadata:
    name: profile-sample
  spec:
    namespaces:
    - dev-sample
  EOF
  ```

  Add the Profile label to the namespace. [profiles.md](profiles.md) has more:

  ```sh
  kubectl label namespace dev-sample koodam.dev/profile=profile-sample
  ```

- **Get the Workspace image.** A Workspace with no `spec.image` uses the chart value `workspace.image`. The default is `ghcr.io/mohanraj00/koodam-workspace`, with the chart `appVersion` as the tag. A new GHCR package is private. The pod can pull the image only after the maintainer makes the package public.
- **Get the RBAC.** For `koodam ssh setup`, you need `get` and `patch` on workspaces in the namespace. For the tunnel, you need `get` on pods and `create` on pods/portforward.

## Make a Workspace

Write `workspace.yaml`:

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: Workspace
metadata:
  name: main
  namespace: dev-sample
spec:
  storage: 20Gi
```

`koodam ssh setup` adds your public key to `spec.sshPublicKeys`, so you do not have to write it. The field accepts public keys only. The API server refuses a private key.

These fields are optional:

| Field | Description |
|---|---|
| `sshPublicKeys` | The public keys that can log in. Each item is 1 `authorized_keys` line. |
| `image` | The container image. If it is empty, the pod uses the default image of the chart. |
| `storage` | The size of the home PVC. The default is `20Gi`. |
| `suspend` | If `true`, the controller blocks the gateway key and stops the pod. The PVC stays. |
| `gateway.model`, `gateway.budgetPerDay` | A gateway key for the pod, for 1 model, with a budget for each day. Without `gateway`, the harnesses use the subscription login only. |
| `gateway.models` | A list of gateway models, in the place of `gateway.model`. The key permits each model of the list, and the first model is the model of the harnesses. Use one of the two forms. If the list changes, the controller blocks the key and makes a new key. |
| `harnesses` | The harnesses in the pod (`claude-code`, `codex`), each with an optional `version` and `libc` (`glibc` or `musl`, default `glibc`). See [The harnesses](#the-harnesses). |

1. Apply the Workspace:

   ```sh
   kubectl apply -f workspace.yaml
   ```

2. Wait for the phase `Running`:

   ```sh
   kubectl wait workspace/main -n dev-sample --for=jsonpath='{.status.phase}'=Running --timeout=5m
   ```

The phase is `Pending`, `Running`, `Suspended` or `Failed`. If the phase is not `Running`, read the conditions with `kubectl describe workspace main -n dev-sample`.

## The harnesses

The controller installs each harness of `spec.harnesses` at each pod start. An init container downloads the binary from the vendor and checks its sha256, as for an Agent run. The binaries are in `/koodam/bin`, read-only. The image has links to them in `/usr/local/bin`, so each SSH command finds them, also with no login shell.

```yaml
spec:
  harnesses:
    - name: claude-code
    - name: codex
      version: 0.47.0
```

- If `version` is empty, the pod gets the latest version at each start. Set `version` to keep the same version after a restart.
- A change to `spec.harnesses` restarts the pod. The home PVC stays.
- If the download or the sha256 check fails, the pod does not start. Read the log with `kubectl logs -n dev-sample main-0 -c harness-claude-code`.
- The install needs egress to the vendor hosts on port 443. The Workspace uses the same installer as an [Agent run](agent-runs.md#harnesses), thus the hosts are the same:

  | Harness | Hosts |
  |---|---|
  | `claude-code` | `downloads.claude.ai` |
  | `codex` | `github.com`, `release-assets.githubusercontent.com` (the download redirect of a release asset) and `rekor.sigstore.dev` (the Sigstore transparency log, for the signature check) |
- In a login shell, a harness that you install in `~/.local/bin` has priority, because `~/.profile` puts `~/.local/bin` first.
- If the controller has no installer image, the condition `Harnesses` is `False` with the reason `NoInstallerImage`, and the pod has no harness.

If the egress proxy is on and the Profile has a [host list](profiles.md#egress-host-list), put these hosts in `spec.egress.allowHosts`. If a host is not on the list, the init container stops, and the pod stays in `Init:CrashLoopBackOff`. This example permits the install of both harnesses:

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: Profile
metadata:
  name: profile-sample
spec:
  namespaces:
  - dev-sample
  egress:
    allowHosts:
    - downloads.claude.ai:443
    - github.com:443
    - release-assets.githubusercontent.com:443
    - rekor.sigstore.dev:443
```

These hosts are for the install only. Add the other hosts that the developer uses, for example the git server and the package registries.

## The pod template

`spec.podTemplate` changes the pod that Koodam makes for a Workspace or an Agent. The controller starts from your template and puts the Koodam parts on top. The Agent has the same field.

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: Workspace
metadata:
  name: dev
spec:
  image: ghcr.io/mohanraj00/koodam-workspace:latest
  podTemplate:
    metadata:
      labels:
        team: data
    spec:
      runtimeClassName: gvisor
      nodeSelector:
        kubernetes.io/os: linux
      containers:
        - name: workspace
          resources:
            requests: {cpu: "1", memory: 2Gi}
            limits: {memory: 4Gi}
```

The main container has the name `workspace` (or `agent` for an Agent). On the main container, you can set `image`, `command`, `args`, `workingDir`, `env`, `envFrom`, `resources` and `volumeMounts`. On the pod, you can set the other fields, for example `runtimeClassName`, `nodeSelector`, `tolerations`, `affinity`, `priorityClassName`, `imagePullSecrets`, extra volumes, sidecars and init containers.

Koodam owns these fields:

- On the pod: `serviceAccountName`, `serviceAccount`, `automountServiceAccountToken`, `enableServiceLinks`, `securityContext`, `restartPolicy`, `activeDeadlineSeconds` and `ephemeralContainers`.
- On the main container: `ports`, `readinessProbe`, `securityContext`, and the env names and mount paths of Koodam.
- On each container: `securityContext` and `hostPort`.
- The names of the Koodam containers and volumes, and the label and annotation keys in the domain `koodam.dev`.
- On the pod, if the egress proxy is on: `dnsPolicy` and `dnsConfig`. The controller replaces your values without an error.

The template cannot use `hostNetwork`, `hostPID`, `hostIPC`, `hostUsers: true`, `shareProcessNamespace` or a `hostPath` volume.

The controller refuses a `serviceAccountToken` source in a projected volume for a Workspace, Agent or AppVersion.

A Workspace pod uses a dedicated ServiceAccount with no grants. The pod and its ServiceAccount both disable automatic token mounts.

The API server refuses the host fields and the pod fields that Koodam owns. The controller refuses the other conflicts with the reason `InvalidPodTemplate`. If you change the template of a Workspace, the controller updates the StatefulSet, and Kubernetes makes the pod again. The home PVC stays. If the new template is not valid, the pod of the previous spec stays.

## Traced egress

If the chart has `egressProxy.enabled: true`, the controller sends the egress of each Agent pod and each Workspace pod through the egress proxy (#142):

- The pod gets `dnsPolicy: None`. Its only DNS server is the proxy. The proxy answers a name outside the cluster domain with its own IP, thus a call to a name on the internet goes to the proxy. The controller removes `hostAliases` from the pod.
- `ANTHROPIC_BASE_URL` and `OPENAI_BASE_URL` point to the `/llm` route of the proxy. The proxy sends the model calls to the gateway.
- The condition `TracedEgress` is `True`. Without the proxy, it is `False` with the reason `NoProxy`.

DNS does not stop a call to an IP address. Thus add the namespace to `workspace.networkPolicy.namespaces`: with the proxy, that policy blocks the egress that does not go to the proxy (see [The Workspace network](profiles.md#with-the-egress-proxy)). The proxy writes a span for each call. [egress-spans.md](egress-spans.md) has the span contract.

## The runtime class

A Workspace pod shares the kernel of the node. For more isolation, run the pod with a sandbox runtime, for example gVisor or Kata Containers. You select the runtime for each Workspace with `runtimeClassName` in the pod template. Koodam does not select a runtime class.

The cluster admin does these steps one time:

1. Install the runtime on the nodes. The documentation of the runtime gives the procedure.
2. Make a RuntimeClass for it:

   ```yaml
   apiVersion: node.k8s.io/v1
   kind: RuntimeClass
   metadata:
     name: gvisor
   handler: runsc
   ```

   If only some nodes have the runtime, add `scheduling.nodeSelector` to the RuntimeClass. Kubernetes then puts the pods of this class only on these nodes.

Then set `runtimeClassName: gvisor` in the pod template of the Workspace. The example in [The pod template](#the-pod-template) shows it.

- If the RuntimeClass does not exist, the API server refuses the pod. The Workspace stays in the phase `Pending`. To see the reason, run `kubectl describe statefulset <workspace>` and read the `FailedCreate` event.
- If the RuntimeClass exists but the node has no handler for it, the pod stays in the phase `Pending`. To see the reason, run `kubectl describe pod <workspace>-0`.
- If you change the runtime class of a running Workspace, Kubernetes stops the pod first. Thus, if the new class does not exist, the Workspace has no pod until you correct the template.

The runtime class is a choice of the user, not a limit. To require a runtime class, the cluster admin adds a ValidatingAdmissionPolicy. This policy refuses each new Workspace pod without the class `gvisor`:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: koodam-runtime-class
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: [v1]
        operations: [CREATE]
        resources: [pods]
  matchConditions:
    - name: workspace-pod
      expression: "has(object.metadata.labels) && 'koodam.dev/workspace' in object.metadata.labels"
  validations:
    - expression: "has(object.spec.runtimeClassName) && object.spec.runtimeClassName == 'gvisor'"
      message: A Koodam pod must use the runtime class gvisor.
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: koodam-runtime-class
spec:
  policyName: koodam-runtime-class
  validationActions: [Deny]
```

- The policy applies only to `CREATE`. Kubernetes does not permit a change of `runtimeClassName` on a pod. Thus an update cannot remove the class, and the policy does not block an update of a pod that existed before the policy.
- The policy applies in all namespaces. To apply it only in some namespaces, add a `matchResources.namespaceSelector` to the binding.
- The controller puts the label `koodam.dev/workspace` on each Workspace pod, on top of the user labels. The pod template cannot set a label in the domain `koodam.dev`. Thus a user cannot remove a Workspace pod from this policy.
- The policy does not apply to the Agent run pods, because they do not have the label `koodam.dev/workspace`. To include them, use this match condition:

```yaml
    - name: koodam-pod
      expression: "has(object.metadata.labels) && ('koodam.dev/workspace' in object.metadata.labels || 'koodam.dev/agent' in object.metadata.labels)"
```

A complete Workspace run under gVisor is not checked yet. The Codex bubblewrap sandbox fails under gVisor with the tested versions. [codex-sandbox.md](codex-sandbox.md) has the check.

## Secrets in the pod template

The pod template of a Workspace, Agent or AppVersion can refer to a Secret in the same namespace. The controller makes the pod, so the pod can read a Secret even if your account cannot read it. The following Secret names are reserved even if the Secret does not exist.

- `koodam-login`
- names that end with `-gateway` or `-ssh-host`
- names that start with `kd-` or `kt-`

The controller also refuses a reference to an existing Secret that an object in the `core.koodam.dev` API group owns. The Workspace gets `Ready=False`. The Agent and AppVersion get `Provisioned=False`. The reason is `InvalidPodTemplate`.

The controller checks the owner only when the Secret exists. The template can refer to a Secret that you make later if the name follows these rules.

## Claims in the pod template

The pod template of a Workspace, Agent or AppVersion can mount a PersistentVolumeClaim in the same namespace. The controller refuses these claims:

- a claim name that starts with `home-` and ends with `-0`, even if the claim does not exist. This is the name form of the home claim of a Workspace, for example `home-sample-ws-0`.
- an existing claim that an object in the `core.koodam.dev` API group owns.
- an existing claim with a label key in the domain `koodam.dev`, or with the label `app.kubernetes.io/managed-by: koodam`. The home claim of each Workspace has the label `koodam.dev/workspace`.

The reason is `InvalidPodTemplate`. To read the metadata of a claim, the controller has the `get` verb on `persistentvolumeclaims`.

## Connect with SSH

1. Configure the connection. You can run the command again:

   ```sh
   koodam ssh setup main -n dev-sample
   ```

   The command does these steps:

   1. If `~/.ssh/koodam_ed25519` does not exist, it makes the key with `ssh-keygen`.
   2. It adds the public key to `spec.sshPublicKeys` of the Workspace.
   3. It writes the host key from the Workspace status to `~/.ssh/koodam_known_hosts`.
   4. It writes the host entry to `~/.ssh/config.d/koodam`.
   5. It asks before it adds `Include config.d/koodam` at the top of `~/.ssh/config`. Use `-y` to add the line with no question.

   koodam never reads the private key.

2. Test the connection:

   ```sh
   koodam ssh test main -n dev-sample
   ```

   The test shows the versions of `tmux`, `git` and each harness in the pod. It fails if `tmux` or `git` is not in the pod.

3. Connect:

   ```sh
   koodam ssh main -n dev-sample
   ```

   The command runs `ssh` and attaches to the tmux session `main`. If the session does not exist, tmux makes it.

If a step fails, run `koodam ssh doctor main -n dev-sample`. It checks the ssh program, the `Include` line, the file modes, the kube context, the RBAC for the port-forward and the phase of the Workspace. Without a Workspace name, it checks each Workspace in `~/.ssh/config.d/koodam`.

## The host name

The host name of a Workspace is `koodam-<workspace>.<namespace>`, for example `koodam-main.dev-sample`. If only 1 Workspace in `~/.ssh/config.d/koodam` has the name `<workspace>`, the short name `koodam-<workspace>` also works. Each SSH client that reads `~/.ssh/config` can use these names:

```sh
ssh koodam-main.dev-sample
```

The host entry uses the user `dev`, the key `~/.ssh/koodam_ed25519`, the file `~/.ssh/koodam_known_hosts` and `ProxyCommand koodam tunnel <namespace>/<workspace>`.

The `ProxyCommand` pins the kube context. It also pins the kubeconfig file if the path is known, so that the entry works in each shell and in a desktop app. `koodam ssh setup` selects the kubeconfig path with these rules:

1. If you give `--kubeconfig`, the entry uses that path.
2. If you do not give `--kubeconfig` and `KUBECONFIG` has exactly 1 path, the entry uses that path, made absolute. Empty list items do not count.
3. If `KUBECONFIG` has more than 1 path, the entry has no kubeconfig path, and the command prints a warning. The entry then works only in a shell with the same `KUBECONFIG`. Run the command again with `--kubeconfig` to pin 1 file.
4. If you give no `--kubeconfig` and no `KUBECONFIG`, the entry has no kubeconfig path. The tunnel reads `~/.kube/config`.

## Limit the upload rate

On some clusters, the port-forward of the Kubernetes API closes when the upload to the pod is fast. The download is not a problem. The symptom:

- `kubectl port-forward` prints `error: lost connection to pod`.
- An SSH client stops with `ECONNRESET` or `Connection reset` when it uploads data. The Claude desktop app cannot connect, because it uploads a server program at the full rate.

A test on a k3s cluster found the limit: an upload of 1 MiB or more at the full rate closed the connection, and an upload at about 1 MB for each second passed. [results/tunnel-upload-civo-2026-11-30.md](results/tunnel-upload-civo-2026-11-30.md) has the results. [cloud-test.md](cloud-test.md#the-upload-limit-of-the-port-forward) has a test for your cluster.

The workaround is an upload rate limit in the host entry. Run the setup again with `--max-upload-rate`:

```sh
koodam ssh setup main -n dev-sample --max-upload-rate 900K
```

The value is a number of bytes for each second, with an optional suffix `K`, `M` or `G` (powers of 1024). The command writes `koodam tunnel --max-upload-rate 900K <namespace>/<workspace>` into the `ProxyCommand`. Each SSH client that uses the host entry then has the limit. The limit applies only to the data from your computer to the pod.

Each setup writes the entry again. A setup with no `--max-upload-rate` removes the limit. Thus give the flag each time that you run the setup for this Workspace.

## Use tmux

`koodam ssh` always attaches to the session `main`. Start the harness in tmux. If the connection stops, the harness continues in the pod. To attach to the same session again, run `koodam ssh main -n dev-sample`.

To use more sessions, run `tmux` commands in the pod. sshd permits 10 sessions on each connection (`MaxSessions 10` in [images/workspace/sshd_config](../images/workspace/sshd_config)).

## The git identity

A Workspace pod has no git identity. If you do not set one, the first `git commit` stops with `Author identity unknown`. Use one of these 2 methods:

- **The pod template.** Set the git env on the `workspace` container in `spec.podTemplate`. The identity is the same at each pod start:

  ```yaml
  spec:
    podTemplate:
      spec:
        containers:
          - name: workspace
            env:
              - {name: GIT_AUTHOR_NAME, value: "Dev User"}
              - {name: GIT_AUTHOR_EMAIL, value: "dev@example.com"}
              - {name: GIT_COMMITTER_NAME, value: "Dev User"}
              - {name: GIT_COMMITTER_EMAIL, value: "dev@example.com"}
  ```

  A change to the pod template makes the pod again. The home PVC stays.
- **The git config.** Run these commands one time in the pod. Git writes them to `~/.gitconfig`, and the home PVC keeps the file when Kubernetes makes the pod again:

  ```sh
  git config --global user.name "Dev User"
  git config --global user.email "dev@example.com"
  ```

If you use the two methods, the env has priority over `~/.gitconfig`.

## Connect the Claude desktop app

1. Run `koodam ssh setup main -n dev-sample`.
2. Run `koodam ssh test main -n dev-sample`.
3. In the Claude desktop app, add an SSH connection to a remote host.
4. Use the host name `koodam-main.dev-sample`. The app reads the host entry from `~/.ssh/config`.

## Connect the Codex app

1. Run `koodam ssh setup main -n dev-sample`.
2. Run `koodam ssh test main -n dev-sample`.
3. Connect with `koodam ssh main -n dev-sample`. The Workspace must have `codex` in `spec.harnesses`. See [The harnesses](#the-harnesses).
4. Store the shared Codex login with `koodam login codex --stdin -n dev-sample`. See [The shared login](profiles.md#codex). A new Workspace gets this login before sshd starts. An existing Workspace with no local login gets it at the next SSH login shell. A new pod can use the stored login while it is valid. A refresh in another Workspace or on the source machine can make it stale. See [Refresh with a shared login](profiles.md#refresh-with-a-shared-login). The login file stays writable so Codex can refresh it.

5. In the Codex app, add an SSH connection with the host name `koodam-main.dev-sample`.

## Suspend and delete

- **Suspend.** Set `spec.suspend` to `true`. The controller blocks the gateway key first, then it stops the pod. The PVC stays. To start the pod again, set `spec.suspend` to `false`.
- **Delete.** Run `kubectl delete workspace main -n dev-sample`. If the Workspace has a gateway key, a finalizer keeps the Workspace until the controller blocks the key. The home PVC stays. If you do not need the files, delete the PVC yourself.
- **Remove the SSH entry.** `koodam ssh remove main -n dev-sample` removes the host entry and the host key. With `--key`, it also removes your public key from the Workspace. It does not remove the `Include` line or the key files.

## Errors

| Condition and reason | Meaning |
|---|---|
| `Ready=False`, `NamespaceNotBound` | No Profile binds the namespace. The phase is `Pending`. |
| `Ready=False`, `Invalid` | The name has more than 52 characters. The phase is `Failed`. |
| `Ready=False`, `InvalidPodTemplate` | The pod template has a field that Koodam owns, or a Secret or claim of Koodam. |
| `Ready=False`, `NameConflict` | An object with the name of a Workspace object exists. |
| `Ready=False`, `PodNotReady` | The pod did not start yet. Read `kubectl describe pod NAME-0`. |
| `Ready=False`, `Held` or `Quarantined` | A [Hold](holds.md) stopped or quarantined the Workspace. |
| `GatewayKey=False`, `RenewFailed` | The controller cannot renew the gateway key. |
| `Harnesses=False`, `NoInstallerImage` | The controller has no installer image. The pod has no harness. |
| `git commit` in the pod stops with `Author identity unknown` | The pod has no git identity. Set it in the pod template or in `~/.gitconfig` (see [The git identity](#the-git-identity)). |
| `Ready=False`, `PodNotReady`, and the log of the init container `harness-<name>` has `EOF` after a vendor URL | Usually, the Profile host list does not permit the host. The egress proxy closes a TLS connection to a host that is not on the list, thus the installer gets only `EOF`. The installer error names the host and the port to permit. Add the host to `spec.egress.allowHosts` (see [The harnesses](#the-harnesses)). |

The API server refuses an image in `spec.image` and in the pod template together, and `model` with `models`. `koodam ssh` stops with `no SSH entry for Workspace NS/NAME` before `koodam ssh setup`.
