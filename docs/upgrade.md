# Upgrade

This page has the upgrade steps of each release. The newest release is first.

## Upgrade to v0.8.0

v0.8.0 is a minor release. The API stays `v1beta1`. No CRD changes, so you do not run `hack/migrate-storage.sh` again. If you upgrade from a release before v0.7.4, first do the steps of [Upgrade to v0.7.4](#upgrade-to-v074).

Run `helm upgrade` with the chart version `0.8.0`. Read the items below before the upgrade.

### The network access to the bundled gateway

This item applies if `gateway.mode` is `bundled`. The gateway and its database get a NetworkPolicy each. After the upgrade, only the parts of Koodam can connect to the gateway. A call from a different client gets no answer.

1. Find each different client of the gateway in the cluster, for example a tool of your team or a metrics server.
2. Name each client in `gateway.bundled.networkPolicy.extraFrom` before the upgrade ([gateway.md](gateway.md#the-network-access-to-the-bundled-gateway)).
3. If you run a spend API in the namespace of the release, give its pods the label `app.kubernetes.io/component: spend-api`.

### The limits of the egress proxy

This item applies if `egressProxy.enabled` is `true`. The pods of one namespace can have 256 open connections together, for each listener of a proxy pod. The proxy closes a tunnel after 24 hours. Set `egressProxy.maxConnectionsPerNamespace` and `egressProxy.maxLife` if your workloads need other values ([traced-egress.md](traced-egress.md#the-connection-limits)).

If `workspace.networkPolicy.namespaces` has namespaces, only the pods of these namespaces can connect to the proxy.

### The start guard

This item applies if `egressProxy.enabled` is `true`. The containers of each App, Agent, Workspace and evidence gate pod now start only after the NetworkPolicy of the pod is active ([traced-egress.md](traced-egress.md#the-start-guard)).

1. Make sure that the network plugin of the cluster enforces NetworkPolicy. If it does not, these pods do not start after the upgrade, and the condition `StartGuard` has the reason `PolicyNotActive`. To keep such an install, set `egressProxy.startGuard.enabled` to `false`.
2. Examine `workspace.networkPolicy.extraEgress` and your own policies that select these pods. No rule can permit TCP port 8081 of the proxy pods. The chart refuses a rule that permits this port to each address.
3. Make sure that `egressProxy.port` and `egressProxy.totalsPort` are not `8081`, `8083` or `8084`. The proxy uses these ports, and the chart refuses them.
4. If you have your own NetworkPolicy on the namespace of the proxy, permit TCP ports 8081 and 8083 to the proxy pods. The kubelet probes now use the port 8084. If your network plugin applies the policy to the traffic from the node, permit this port also. If port 8083 is blocked, no evidence gate starts. If port 8081 is blocked, the guard ends with no test.
5. Make sure that the App and evidence gate pods can pull the image of the controller. If the image needs a pull secret, refer to [the start guard](traced-egress.md#the-start-guard).
6. Make sure that no `podTemplate` has a container with the name `koodam-start-guard`.
7. Add 2 to 3 seconds to a short `deadlineSeconds` of an Agent or of an evidence gate.

Each App pod and each Workspace pod starts again one time after the upgrade, also a Workspace with its own `spec.image`. An evidence gate that runs during the upgrade starts again, also if its Job ended and the controller did not read the report.

After a rollback to an older release, the pods have no guard. A condition `StartGuard` from before the rollback stays, and you can ignore it. If the pod of a Workspace waits for the guard at that time, delete the pod.

### The Workspace restart of v0.8.0

The default Workspace image and the harness installer image change to the images of v0.8.0. Thus each running Workspace pod with no `spec.image` or with a harness starts again one time after the upgrade. The home PVC stays. Close the open SSH sessions before the upgrade.

### The claim check runs in a separate pod

This item applies if `apps.claimCheck.issuer` is set. An install with no issuer has no check pods.

Before this change, the claim check is the container `koodam-claim` in each AppVersion pod. After it, each AppVersion has a separate Deployment of the check in a namespace that only the operator controls, the check namespace. The route sends each request to the check, and the check sends each permitted request to the Service of the version.

Do these steps before the upgrade:

1. Make sure that each App listens on its pod IP, or on all interfaces, on each declared port. An App that listens only on the loopback address cannot get a request from the check pod. Make a new AppVersion with a corrected image or configuration, and move the traffic to it.
2. Select the check namespace. The default is the namespace of the install with the suffix `-checks`. The chart makes it. Give no user of an App namespace a permission in it, because it has the seeds of the tenant tokens.
3. Make sure that the Gateway API of the cluster has the `ReferenceGrant` kind. A route of an App namespace needs it to use a Service of the check namespace.
4. Find each direct caller of the Service `kd-<version>`, for example a job in the cluster. After the upgrade, this Service accepts only the check pods of the version. Move the caller to the route.
5. Find each program that reads the App ingress spans from the AppVersion pods. After the upgrade, the spans are in the log of the check pods.

The controller changes each version in this order:

1. It makes the seed of the tenant token, the limits file, the NetworkPolicy and the Deployment of the check in the check namespace. The old path still serves. The controller waits until each check pod is ready.
2. It closes the old path: the NetworkPolicy of the version permits ingress only from the check pods of the version. From this time, a request on the old path fails.
3. It changes the Service of the version to the ports of the `app` container, and it starts the new pods with no check container.
4. It makes the Service of the check and the `ReferenceGrant`. Then the App controller changes the route, and the gate pod of a version with an open gate uses the same Service.
5. It sets `ClaimCheck=True` with the reason `Enforced` after the old pods stop. Before that, the reason is `OldPods`.

While a version waits in step 1, its condition `Provisioned` has the reason `ClaimCheckNotReady` and its condition `ClaimCheck` has the reason `OldPath`. The old path serves only if the version has `ClaimCheck=True` before the upgrade. A different version gets no request until its check pods can serve. The versions of one namespace can have a maximum of 100 check pods together ([apps.md](apps.md#the-signed-claim-check)). A version that does not fit has the reason `ClaimCheckFull` and stays on its old path. The old Secret `kd-<version>-tenant-token` and the old ConfigMap `kd-<version>-tenants` stay in the App namespace until you delete the AppVersion. The controller does not use them. The old seed signs no valid token after the change, because the status of the version has the new public key.

Plan for a short outage of each App between step 2 and the change of the route. In 4 upgrades of a test App with 2 replicas, it was from 1.3 s to 2.3 s ([results](results/upgrade-v0.7.4-claim-check.json)). A request in this time fails. In the test, the route sent no request to the App with no check. A tenant token from before the change is not valid after it, so the App must use the token of a new request for its next model call.

### Downgrade to v0.7.4

Run `helm rollback`. Plan for a longer outage than in the upgrade: in 4 tests, it was from 27.2 s to 28.4 s ([results](results/upgrade-v0.7.4-claim-check.json)). The chart removes the check namespace with all its objects, and the controller of the old release puts the check container in the AppVersion pods again. Requests fail until the route has the old Service again. The old release has the limit of [#332](https://github.com/mohanraj00/koodam/issues/332): a container of the App can bind the check port while the check container starts again.

## Upgrade to v0.7.4

v0.7.4 is a patch release of v0.7.3. The API stays `v1beta1`. The storage version of each CRD does not change, so you do not run `hack/migrate-storage.sh` again. If you upgrade from a release before v0.7.3, first do the steps of [Upgrade to v0.7.3](#upgrade-to-v073).

Run `helm upgrade` with the chart version `0.7.4`. Read the items below before the upgrade.

### The AppVersion CRD and the Agent CRD

The AppVersion CRD gets the optional fields `spec.gate.contentDigest`, `spec.gate.nookku.releaseGates` and `status.evidence.recordKind`, in `v1alpha1` and `v1beta1`. `spec.gate.nookku.gateFile` becomes optional. The Agent CRD gets the optional field `status.evidence.recordKind` and new description text. The other CRDs do not change.

- `helm upgrade` changes the AppVersion CRD if `apps.enabled` and `apps.sharedResources` are `true`.
- `helm upgrade` changes the Agent CRD if `conversion.enabled` is `true`.
- If your cluster has 2 installs, first upgrade the install that owns the CRDs.

If you apply the CRDs without the chart, apply the AppVersion CRD of v0.7.4 before the new controller starts. The file is `config/apps/crd/bases/core.koodam.dev_appversions.yaml`. Use `kubectl apply --server-side --force-conflicts`. With the old CRD, the API server does not keep the new fields. The Agent controller does not write `recordKind`, so the order of the Agent CRD has no effect.

### The new evidence gate fields

The release form (`releaseGates`) and the content digest (`contentDigest`) are new in v0.7.4. [evidence-gate.md](evidence-gate.md#the-release-form) has the rules. A version with none of these fields keeps its evidence and its weight.

Use the new fields only after each controller in the cluster is v0.7.4. The Deployment can be Available while a v0.7.3 pod still runs. Thus wait for the end of the rollout, and then make sure that no v0.7.3 controller pod stays:

```sh
kubectl rollout status deployment/<fullname>-controller-manager -n <namespace>
kubectl get pods -n <namespace> -l control-plane=controller-manager \
  -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.containers[0].image}{"\n"}{end}'
```

A v0.7.3 controller ignores the new fields:

- With `contentDigest`, it can give traffic to a version with content that the gate did not name. The v0.7.4 controller refuses such a record with the reason `SubjectMismatch`.
- With only `releaseGates`, it gives the reason `NotVerified`.

The 2 reasons are final. Make a new AppVersion after the upgrade.

The gate image of a version with `releaseGates` must have Nookku 1.1.0 or later.

### A gate with no gateFile

`spec.gate.nookku.gateFile` is now optional. A gate has exactly one of `gateFile` and `releaseGates`. Each manifest from before v0.7.4 stays valid. If a client or a script reads an AppVersion, it must accept a gate with no `gateFile` ([compatibility.md](compatibility.md#the-gate-file-of-an-appversion)).

### Nookku 1.1.0 in the data image

The Nookku data image of v0.7.4 (`ghcr.io/mohanraj00/koodam-nookku`) has Nookku 1.1.0. The upgrade does not change `nookku.image`. To use Nookku 1.1.0 in the [Nookku preset](nookku-preset.md), set `nookku.image` to the digest of the v0.7.4 image. The gate of an AppVersion uses the Nookku of your gate image, so the new data image does not change it.

### The Workspace restart of v0.7.4

The default Workspace image and the harness installer image change to the images of v0.7.4. Thus each running Workspace pod with no `spec.image` or with a harness starts again one time after the upgrade. The home PVC stays. Close the open SSH sessions before the upgrade.

### Downgrade to v0.7.3

If no AppVersion uses `contentDigest` or `releaseGates`, start at step 5. If not, do these steps in this order:

1. Create no new AppVersion with `contentDigest` or `releaseGates`.
2. Wait until each gate of such a version has an end state.
3. Move the traffic to versions with none of these fields.
4. [Retire](apps.md#retire-a-version) and delete each version with one of these fields, also a version with no traffic. A v0.7.3 controller gives `True/Passed` for each stored record with the verdict `pass`, also for a record that v0.7.4 refused.
5. Downgrade to v0.7.3. With the chart, `helm upgrade` with the chart version `0.7.3` also puts back the v0.7.3 CRDs. Without the chart, downgrade the controller, and then the CRDs if necessary.

## Upgrade to v0.7.3

v0.7.3 is a patch release of v0.7.2. The API stays `v1beta1`. The storage version of each CRD does not change, and no CRD changes, so you do not run `hack/migrate-storage.sh` again. If you upgrade from a release before v0.7.2, first do the steps of [Upgrade to v0.7.2](#upgrade-to-v072).

Run `helm upgrade` with the chart version `0.7.3`. Read the items below before the upgrade.

### The model registry

The items of `gateway.bundled.litellm.modelList` can have the new registry keys `version`, `namespaces`, `retireAfter` and `download`. For an existing gateway, the new value `gateway.models` gives the same keys. [gateway.md](gateway.md#the-model-registry) has the keys and the rules.

- With no registry key, the chart renders the same objects as the chart of v0.7.2, apart from the version and the images. No step is necessary.
- If a `modelList` item already has a key with one of these names, the chart now reads it as a registry key and removes it from the route list. Check your values before the upgrade.
- The chart refuses a registry key that is not valid, for example `namespaces` with no `version`. [gateway.md](gateway.md#the-model-registry) lists each refusal.
- With a registry key, the chart renders the ConfigMap `<fullname>-model-registry`, and the controller reads it. A change of the registry starts the controller again.

The controller can write 2 new condition reasons: `ModelNotPermitted` and `ModelRetired`. A client that reads the condition reasons of an Agent, a Workspace, a TestKey or an AppVersion must accept them. [gateway.md](gateway.md#the-refusals) gives the result for each kind. At the `retireAfter` time of a model, the controller removes the model from each live key. If no model of a key stays, it revokes the key ([gateway.md](gateway.md#a-live-key-at-the-retirement-time)).

### The models of a live gateway key

The controller now reads the models of a live gateway key from the gateway, not from the `koodam.dev/gateway-models` annotation of the run Secret. After a start, the controller reads the models of each live key from the gateway one time. If the gateway is not available, the reconcile of a running Agent gives an error and tries again with a backoff. The end of a Job does not wait for this call.

### The model file server

The chart value `modelFiles.enabled` is `false` by default, and the upgrade adds no object for it. To serve the model files, do the steps of [gateway.md](gateway.md#downloadable-model-files) before you set `modelFiles.enabled: true`:

1. Add a `download` key to each registry item that clients can download. The chart refuses `modelFiles.enabled: true` with no such item.
2. Make the Ed25519 signing key and its Secret. Set `modelFiles.signingKeySecret.name`. The chart does not make or read the Secret.
3. Put each file on a volume at `sha256/<hex digest>`, and set `modelFiles.volume`.
4. Give the public key to the clients of `koodam model fetch`.

The routes of the server have no caller check. If a file is not for each caller, put your own access control in front of the Service ([threat-model.md](threat-model.md#t15-a-client-runs-a-changed-or-retired-model-file)).

### The Workspace restart of v0.7.3

The default Workspace image and the harness installer image change to the images of v0.7.3. Thus each running Workspace pod with no `spec.image` or with a harness starts again one time after the upgrade. The home PVC stays. Close the open SSH sessions before the upgrade.

## Upgrade to v0.7.2

v0.7.2 is a patch release of v0.7.1. The API stays `v1beta1`. The storage version of each CRD does not change, so you do not run `hack/migrate-storage.sh` again. If you upgrade from a release before v0.7.1, first do the steps of [Upgrade to v0.7.1](#upgrade-to-v071).

Run `helm upgrade` with the chart version `0.7.2`. Read the items below before the upgrade.

### The SpendBudget CRD

The SpendBudget CRD gets the optional fields `spec.egressBytesPerRun`, `spec.egressAtCap`, `status.egressReserved` and `status.reservations[].egressBytes`, in `v1alpha1` and `v1beta1`. `helm upgrade` changes the CRD. The change adds fields only. A SpendBudget with none of the new fields keeps its ledger behavior. The other CRDs do not change.

If you apply the CRDs without the chart, apply the SpendBudget CRD of v0.7.2 before the new controller starts. The new controller writes the new status fields, and the API server removes the fields that the old CRD does not have.

### The egress proxy

- The proxy now counts the egress bytes of a run during the copy. A new connection of a run gets the refusal while a connection of the run above the cap is still open. Before, the refusal came only after that connection ended.
- The chart gives the proxy the new flag `--replicas`, from `egressProxy.replicas`. The flag has an effect only for a SpendBudget with `egressBytesPerRun`. With only `egressBytes`, each proxy pod applies the full cap of a run, as before.
- The upgrade starts new proxy pods, which have no totals. The span log keeps the totals of the old pods.

### The hard egress byte limit

To make the egress byte limit a hard limit, set `spec.egressBytesPerRun` and `spec.egressAtCap: Close` in the SpendBudget. [spend-budgets.md](spend-budgets.md#the-hard-limit) has the rules and the bound. The fields apply to the runs that start after the change.

- With `egressBytesPerRun`, each proxy pod applies the cap of a run divided by `egressProxy.replicas`. A proxy pod can thus refuse a connection when the total of the run on all the proxy pods is between its cap divided by the count and its cap.
- Change the count of the proxy pods only with `egressProxy.replicas`. A scale of the proxy Deployment without the chart gives each proxy pod an incorrect part of the cap.

### The Workspace restart

The default Workspace image changes to the image of v0.7.2. The harness init containers use the manager image, which also changes. Thus each running Workspace pod with no `spec.image` or with a harness starts again one time after the upgrade. The home PVC stays. Close the open SSH sessions before the upgrade.

After the restart, the Codex wrapper adds `--no-daemon` when the command opens the Codex screen ([codex-sandbox.md](codex-sandbox.md#the-codex-screen-and-the-background-server)).

### The bundled gateway

With `values-bundled.yaml`, the LiteLLM pod gets the init container `wait-for-postgres`, and it starts again one time after the upgrade. While PostgreSQL is not ready, the pod status is `Init:0/1` ([gateway.md](gateway.md)).

### The egress proxy without Apps

In v0.7.1, the controller did not start with `egressProxy.enabled: true` and `apps.enabled: false`. The v0.7.2 chart writes the 2 missing flags, so no step is necessary for this combination.

## Upgrade to v0.7.1

v0.7.1 is a patch release of v0.7.0. The API stays `v1beta1`. The storage version of each CRD does not change, so you do not run `hack/migrate-storage.sh` again. If you upgrade from a release before v0.7.0, first do the steps of [Upgrade to v0.7.0](#upgrade-to-v070).

Run `helm upgrade` with the chart version `0.7.1`. Read the items below before the upgrade.

### The SpendBudget CRD

The SpendBudget CRD gets the optional fields `spec.egressBytes` and `status.egressBytes`, in `v1alpha1` and `v1beta1`. `helm upgrade` changes the CRD. The change adds fields only. A SpendBudget with no `spec.egressBytes` works as before, and the controller does not count its egress bytes. The other CRDs do not change.

### The egress byte limit

To limit the egress bytes of the Agent runs of a namespace, set `spec.egressBytes` in its SpendBudget. The limit needs the egress proxy. [spend-budgets.md](spend-budgets.md) has the rules.

- The limit is not a hard limit. Each proxy pod applies the cap of a run, and a connection that is open at the cap continues. [#599](https://github.com/mohanraj00/koodam/issues/599) makes it a hard limit in a later release.
- The chart adds the totals port of the proxy, `egressProxy.totalsPort` (8082). The proxy Service does not have this port. The NetworkPolicy of the proxy permits only the controller pods to it. If your cluster has its own network policies, permit the controller pods to this port of the proxy pods.
- The proxy ServiceAccount gets `create` on `tokenreviews`. The controller gets a projected token for the audience `koodam-egress-proxy`.
- The proxy pods and the manager pod start again after the upgrade.

### Refused pod template claims

The pod template check of the Agent, the Workspace and the AppVersion refuses 2 more types of volume claim:

- a claim name of the form `home-<name>-0`, also if the claim does not exist;
- an existing PersistentVolumeClaim that a Koodam object owns or labels, for example the home claim of a different Workspace.

Before the upgrade, find the templates that refer to such a claim, and change them. A Workspace with such a template keeps its last valid StatefulSet, and its status shows the reason `InvalidPodTemplate`. The controller role gets the verb `get` on `persistentvolumeclaims`.

### The Workspace image

The default Workspace image changes to the image of v0.7.1. Thus each running Workspace pod with no `spec.image` starts again one time after the upgrade. The home PVC stays. Close the open SSH sessions before the upgrade.

The new image gives `~/.codex` mode 700 also on a volume that applies `fsGroup` ([#588](https://github.com/mohanraj00/koodam/issues/588)). A Workspace with its own `spec.image` keeps its image. It gets this fix only if its image has the script `koodam-codex-login` of v0.7.1.

### Nookku 1.0.0

The evidence gate and the Nookku data image pin Nookku 1.0.0. Nookku 1.0.0 has the new verdict `inconclusive` (exit code 3). For this verdict, the gate sets the condition `Evidence` to `False` with the new reason `Inconclusive`, and writes no record. The stop is final for the AppVersion. If a tool or an alert reads the reasons of the condition `Evidence`, add this reason to it. [evidence-gate.md](evidence-gate.md) has the pin and the check.

### SSH entries

`koodam ssh setup` writes a new form of the host entry in `~/.ssh/config.d/koodam`. An entry from v0.7.0 continues to work. Run `koodam ssh setup` again for a Workspace to get these changes in its entry:

- If `--kubeconfig` is empty and `KUBECONFIG` has exactly 1 path, the entry has that path, made absolute. Thus the entry works in a shell or a desktop app with no `KUBECONFIG`. If `KUBECONFIG` has more than 1 path, give `--kubeconfig`.
- If the port-forward of your cluster closes at a fast upload, give `--max-upload-rate`, for example `900K`. The default is no limit. [workspaces.md](workspaces.md) has the symptom and the workaround.

## Upgrade to v0.7.0

v0.7.0 adds the API version `core.koodam.dev/v1beta1`. The API server serves `v1alpha1` and `v1beta1`. `v1beta1` is the storage version. `v1alpha1` is deprecated: each `v1alpha1` request gets a warning.

Your `v1alpha1` manifests and clients continue to work. The API server converts each object between the 2 versions.

### What changes

- **The CRDs are chart templates.** Before v0.7.0, the 7 core CRDs were in the `crds/` folder of the chart, and `helm upgrade` did not change them. From v0.7.0, `helm upgrade` changes them. `helm uninstall` keeps them.
- **A conversion webhook.** The chart installs the Deployment `<release>-conversion` with 2 replicas. The API server calls it to convert an Agent, a Workspace or a TestKey. The other kinds have the same schema in the 2 versions, and the API server converts them with no webhook.
- **Less text in `kubectl explain`.** The CRDs of the Agent, the Workspace and the AppVersion have no description text for the Kubernetes pod template fields. `kubectl explain` shows no text for these fields. `kubectl explain pod.spec` has the text. The descriptions of the koodam fields stay.
- **2 fields have a different form in `v1beta1`:**
  - `TestKey.spec.testID` has the name `spec.testRunID`.
  - `spec.harness.plugins` of an Agent and `spec.harnesses[].plugins` of a Workspace are a set of at most 8 preset names. In `v1alpha1`, the only permitted value is `nookku`.

### Step 1: adopt the CRDs

Do this step one time, before `helm upgrade`, for a release that you installed before v0.7.0. It gives the 7 core CRDs to your Helm release. It changes no object and no schema.

Set the release name and the release namespace of your install:

```sh
RELEASE=koodam
NAMESPACE=koodam-system
for crd in agents approvalrecords holds profiles spendbudgets testkeys workspaces; do
  kubectl label crd "$crd.core.koodam.dev" app.kubernetes.io/managed-by=Helm --overwrite
  kubectl annotate crd "$crd.core.koodam.dev" meta.helm.sh/release-name="$RELEASE" \
    meta.helm.sh/release-namespace="$NAMESPACE" --overwrite
done
```

If you do not do this step, the chart refuses the upgrade and names the CRD.

**2 installs in one cluster:** only one install owns the CRDs and the conversion webhook. Do the step for that install. In the other install, set `conversion.enabled` to `false`.

### Step 2: upgrade the chart

Run `helm upgrade` as usual. The chart changes the CRDs and installs the conversion webhook.

- For some seconds after the CRD change, the webhook pods are not ready. During this time, a write of an Agent, a Workspace or a TestKey fails. The controller tries again.
- The chart makes the webhook certificate and keeps it in the Secret `<release>-conversion-tls`. The [chart README](../charts/koodam/README.md#the-webhook-certificate) has the other options.

**Install with kustomize:** `config/default` now has the conversion webhook, and it gets its certificate from cert-manager. Thus cert-manager must be in the cluster before `make deploy`. `make install` applies the CRDs with no conversion webhook, because it builds `config/crd` only. Use it for a cluster that has no v1alpha1 object of an Agent, a Workspace or a TestKey. With no webhook, the API server drops `spec.testID` of a v1alpha1 TestKey. `make deploy` adds the webhook to the 3 CRDs.

### Step 3: move the stored objects to v1beta1

After the upgrade, the API server writes each new or changed object as `v1beta1`. An object that nobody changes stays as `v1alpha1` in the storage. The script `hack/migrate-storage.sh` writes each object again as `v1beta1`, then sets `status.storedVersions` of each CRD to `v1beta1` only.

Run it one time, as a cluster admin, when the conversion webhook is ready:

```sh
hack/migrate-storage.sh
```

- The script changes no field of an object. A second run makes no change.
- The script needs kubectl 1.24 or later. To use a different command, set `KUBECTL`, for example `KUBECTL="kubectl --context staging"`.
- v0.7.0 works if you do not run the script. But do it soon: after it, the controller reads the stored objects with no conversion. The script is mandatory before the release that removes `v1alpha1`.

### Gateway customers of TenantQuota

The gateway customer of a TenantQuota now has the ID `<namespace>/<label>`. The controller does not move the old customer records. After the upgrade, each TenantQuota gets a new customer, and its spend and request counts of the current period start at 0. Thus each tenant can use its full limit again in the period of the upgrade. If this is not acceptable, upgrade at the start of a period. Then delete each old customer (ID = the raw tenant label) with the gateway customer delete call. See [tenants.md](tenants.md#upgrade-from-v060).

If you set `apps.claimCheck.tenantToken=false`, the app sets the customer ID of each model call. In v0.6.0, the app sent the raw tenant label. After the upgrade, the gateway does not count a call with the raw label for the TenantQuota, so the limits of the TenantQuota do not apply to it. Change the app to send `<namespace>/<label>` as the `user` field at the time of the upgrade. See [tenants.md](tenants.md).

### Workspace pods start again

The Workspace controller sets a new ServiceAccount `workspace-<name>` in each Workspace StatefulSet. Thus each running Workspace pod starts again one time after the upgrade. The home PVC stays, so the files in the home folder stay. Close the open SSH sessions before the upgrade.

The controller now refuses a pod template that refers to the Secret `koodam-login`, to a Secret name that ends with `-gateway` or `-ssh-host`, or that projects a ServiceAccount token. Before the upgrade, find such templates and change them. A Workspace with such a template keeps its last valid StatefulSet, and its status shows the reason `InvalidPodTemplate`.

### If the conversion webhook is not ready

A CRD conversion has no failure policy. If the API server cannot call the webhook, it fails the request:

- A read or a write of an Agent, a Workspace or a TestKey fails if the request version is not the stored version of the object. The error names the conversion webhook. No object changes.
- A request for a different kind, for example a Hold, does not use the webhook and continues to work.
- The delete of a namespace can wait until the webhook is ready, because the API server lists each resource of the namespace.

The webhook has a cap on the conversion requests in progress. A request over the cap gets HTTP 429, and the API server tries again.

### The network access to the webhook

In the default configuration, the API server gives no client certificate to a conversion webhook. Thus the webhook cannot identify its client. It holds no data and it has no API access, but a client that can connect can use its CPU and its memory.

- The NetworkPolicy of the webhook permits ingress only on the webhook port, and it permits each source by default. The API server is not a pod on many clusters, so the chart cannot select it.
- **To permit only the API server:** set `conversion.networkPolicy.from` to a list of peers (`NetworkPolicyPeer`), for example an `ipBlock` with the address range of the control plane. Make sure that a conversion works after the change: read a v1alpha1 Agent.
- **Install with kustomize:** add `from` to the ingress rule of the NetworkPolicy `conversion` in `config/manager/conversion.yaml`, or use a patch.
- The policy has an effect only if the CNI enforces NetworkPolicy.

### Downgrade

A downgrade to a release before v0.7.0 is not a `helm rollback`. Helm keeps the CRDs. They keep `v1beta1` as the storage version, and 3 of them name the conversion webhook. The API server refuses the removal of `v1beta1` from a CRD while `status.storedVersions` has it. This release has no downgrade procedure. Do the upgrade in a test cluster first.

### The removal of v1alpha1

| Release | `v1alpha1` |
|---|---|
| v0.7.0 | Served and deprecated. |
| v0.8.0 | Served and deprecated. |
| v0.9.0 | Not served. The upgrade needs step 3. |
| The release after v0.9.0 | Removed. |
