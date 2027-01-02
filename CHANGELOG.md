# Changelog

This file records the changes for each Koodam version. The newest version is first.

## Unreleased

### Apps

- A `TenantQuota` can give each caller of its tenant a maximum of requests, a maximum of spend and a rate limit, in `spec.callers`. Thus one caller cannot use the full quota of the tenant. The gateway and the claim check refuse a caller at its limit, and `koodam usage --by caller` shows the use of each caller. The chart value `tenants.callerLimits` turns this on, and it is off by default. [docs/tenants.md](docs/tenants.md#the-limits-of-a-caller) has the rules ([#666](https://github.com/mohanraj00/koodam/issues/666)).
- The page [docs/app-https.md](docs/app-https.md) has the steps for an App with a public HTTPS address: the Gateway, the certificate and its renewal, the DNS record, and the controls that must be on before that. A kind test does the steps with a test certificate authority ([#643](https://github.com/mohanraj00/koodam/issues/643)).
- The page [docs/app-signin.md](docs/app-signin.md) has the steps for a browser sign-in in front of the claim check, with the OIDC policy of Envoy Gateway. It says which part gives each control: the cookies, the session time, the refresh, the sign-out and the protection against a forged cross-site request. A kind test signs in, signs out and lets a session expire with a test issuer ([#656](https://github.com/mohanraj00/koodam/issues/656)).
- The TenantQuota controller reads the use of more than one tenant at the same time. The chart value `tenants.usageWorkers` is the bound, with a default of 8. The controller finds the quotas of a tenant label with an index and does not read all quotas of the namespace, and its own status write does not start a second read. It reads the spend of all tenants in one gateway call ([#713](https://github.com/mohanraj00/koodam/issues/713)).
- The example [examples/app-monitor](examples/app-monitor) checks one synthetic operation of an App from outside its cluster. It also reads the claim-check metrics and the batch snapshot, and it sends one alert for each incident to a primary and an alternate route ([docs/app-monitor.md](docs/app-monitor.md), [#706](https://github.com/mohanraj00/koodam/issues/706)).
- The operator can select Apps whose records have no identifying field, with the chart value `apps.protectedRecords`. The list is empty by default, and then each record stays the same. For an App in the list, the ingress span has no caller and no tenant. The egress record has a new version 3 with no address, host, pod or user. The manager log has no tenant label in the namespace of the App. One App in the list turns off the access log and the error log of the bundled gateway for all its callers, also for Apps, Agents and Workspaces that are not in the list, and the gateway keeps no record of a failed call. The egress record keeps the status and the reason of each call. An operator who needs both can run a separate gateway. The quota records of the gateway keep the tenant label, and the page calls them restricted data. If `gateway.bundled.guard.enabled` is set, the gateway starts again one time at the upgrade, because the source of the guard hook changed ([docs/protected-records.md](docs/protected-records.md), [#707](https://github.com/mohanraj00/koodam/issues/707)).
- The operator can permit requests with no claim for selected Apps, with the chart value `apps.anonymous`. The list is empty by default, and each other App keeps its claim check. The check pods of an App in the list apply a body limit and a rate limit for the full App, and they remove the address of the sender. The span has the outcome `anonymous`, and a refusal has the reason `AppRateLimited`, `BodyTooLarge` or `AppBusy` ([docs/anonymous-apps.md](docs/anonymous-apps.md)).

### Gateway

- The page [docs/records.md](docs/records.md) lists each record on the path of an App model call, and says if it can have the caller, the tenant or the namespace. No record has the body of a model call that succeeds. The page also names the records that can have the text of a provider error. A kind test makes a model call with markers and searches each record. The chart sets `store_prompts_in_spend_logs` to `false` and refuses the gateway variables that can keep a body ([#669](https://github.com/mohanraj00/koodam/issues/669)).
- An App can send the provider key of its caller with one model call. `gateway.bundled.callerKeys` sets the providers and the model routes. The egress proxy seals the key, so the gateway and its database do not get it. Without this setting, the egress proxy refuses a model call with the header `Koodam-Provider-Key` ([docs/gateway.md](docs/gateway.md#a-provider-key-of-the-caller)).

### CLI

- `koodam tunnel` gives the error of a failed stdin also when the remote side ends at the same time. Before, it could end with no error ([#653](https://github.com/mohanraj00/koodam/issues/653)).

### Egress proxy

- The egress proxy removes the header `Koodam-Caller` of the pod from each model call, so the gateway gets no caller label from an App ([#666](https://github.com/mohanraj00/koodam/issues/666)).
- The DNS responder of the egress proxy sends a query for a name of the cluster domain again after 1 second if the cluster DNS does not answer. The total wait stays at 5 seconds. Before, one lost packet gave SERVFAIL, and the lookup of an outside name failed ([#519](https://github.com/mohanraj00/koodam/issues/519)).

## v0.8.0 (2026-12-13)

v0.8.0 is a minor release. The API stays `v1beta1`, and `v1alpha1` is served and deprecated. No CRD changes. [Upgrade notes for v0.8.0](#upgrade-notes-for-v080) lists the changes that need a step, and [docs/upgrade.md](docs/upgrade.md#upgrade-to-v080) has the steps.

### Upgrade notes for v0.8.0

- **The network access to the bundled gateway.** Only the parts of Koodam can connect to the bundled gateway. If a different client in your cluster calls it, name the client in `gateway.bundled.networkPolicy.extraFrom` before the upgrade ([docs/upgrade.md](docs/upgrade.md#the-network-access-to-the-bundled-gateway)).
- **The claim check runs in its own pods.** This change applies if `apps.claimCheck.issuer` is set. Each App has a short outage at the upgrade, and a longer one at a downgrade. A program that reads the App ingress spans must read the log of the check pods ([docs/upgrade.md](docs/upgrade.md#the-claim-check-runs-in-a-separate-pod)).
- **The start guard.** With the egress proxy, the containers of an App, Agent, Workspace or evidence gate pod start only after the NetworkPolicy of the pod is active. These pods do not start on a cluster whose network plugin does not enforce NetworkPolicy, unless you set `egressProxy.startGuard.enabled` to `false`. Each App and Workspace pod starts again one time ([docs/upgrade.md](docs/upgrade.md#the-start-guard)).
- **The limits of the egress proxy.** A namespace can have 256 open connections for each listener of a proxy pod, and a tunnel has a maximum life of 24 hours ([docs/upgrade.md](docs/upgrade.md#the-limits-of-the-egress-proxy)).
- **Workspace restart.** Each running Workspace pod with no `spec.image` or with a harness starts again one time after the upgrade. The home PVC stays ([docs/upgrade.md](docs/upgrade.md#the-workspace-restart-of-v080)).

### Apps

- The signed claim check runs in its own pods, in a namespace that only the operator controls. If the check is down, each request fails, and no container of the App can receive it. The App ingress spans are in the log of the check pods ([docs/apps.md](docs/apps.md#the-signed-claim-check), [#492](https://github.com/mohanraj00/koodam/issues/492), [#332](https://github.com/mohanraj00/koodam/issues/332)).
- The claim check can give the `app` container more claims of the token, for example the roles of the caller. `apps.claimCheck.claimHeaders` names each claim and its header, with the prefix `Koodam-Claim-`. The default is an empty list ([docs/apps.md](docs/apps.md#selected-claims), [#655](https://github.com/mohanraj00/koodam/issues/655)).

### Gateway

- The bundled gateway and its database get a NetworkPolicy each. Only the controller, the egress proxy and a spend API in the release namespace can connect to the gateway, and only the gateway can connect to the database. With no egress proxy, the Agent, Workspace and App pods can also connect to the gateway. A spend API needs the label `app.kubernetes.io/component: spend-api` ([docs/gateway.md](docs/gateway.md#the-network-access-to-the-bundled-gateway), [#558](https://github.com/mohanraj00/koodam/issues/558)).

### Egress proxy

- The containers of a user start after the network policy is active. The first init container of each App, Agent, Workspace and evidence gate pod waits for the policy. The condition `StartGuard` gives the reason if a pod does not start. Each pod start takes 2 to 3 seconds more. `egressProxy.startGuard.enabled` turns it off. The results and the limits are in the same page ([docs/traced-egress.md](docs/traced-egress.md#the-start-guard), [#693](https://github.com/mohanraj00/koodam/issues/693)).
- The egress proxy limits the open connections for each namespace, and a tunnel has a maximum life. `egressProxy.maxConnectionsPerNamespace` is 256 by default, for each listener of a proxy pod. `egressProxy.maxLife` is 24 hours by default. The proxy closes the connection after each refusal. If `workspace.networkPolicy.namespaces` has namespaces, the NetworkPolicy of the proxy admits only the pods of these namespaces ([docs/traced-egress.md](docs/traced-egress.md#the-connection-limits), [#554](https://github.com/mohanraj00/koodam/issues/554)).

### Docs

- The page [docs/external-secrets.md](docs/external-secrets.md) has the steps to keep the values of an App in an external secret manager, with External Secrets Operator: the first sync, a rotation and a source that does not answer. A kind test does the steps ([#658](https://github.com/mohanraj00/koodam/issues/658)).
- `SECURITY.md` names the current supported version and the current API. `make test-tools` fails if they do not agree with the release ([#663](https://github.com/mohanraj00/koodam/issues/663)).

### Build

- The Go toolchain is go1.26.12, and `golang.org/x/net` is v0.64.0 ([#675](https://github.com/mohanraj00/koodam/pull/675)).

## v0.7.4 (2026-12-08)

v0.7.4 is a patch release of v0.7.3. The API stays `v1beta1`, and the storage version of each CRD does not change. [Upgrade notes for v0.7.4](#upgrade-notes-for-v074) lists the changes that need a step, and [docs/upgrade.md](docs/upgrade.md#upgrade-to-v074) has the steps. [docs/compatibility.md](docs/compatibility.md#the-gate-file-of-an-appversion) has the compatibility statement of the new gate fields.

### Upgrade notes for v0.7.4

- **The new evidence gate fields.** `spec.gate.contentDigest` and `spec.gate.nookku.releaseGates` of an AppVersion are optional. `helm upgrade` changes the AppVersion CRD. If you apply the CRDs without the chart, apply the AppVersion CRD before the new controller starts ([docs/upgrade.md](docs/upgrade.md#the-appversion-crd-and-the-agent-crd)). Use the new fields only after the rollout of the v0.7.4 controller ends ([docs/upgrade.md](docs/upgrade.md#the-new-evidence-gate-fields)).
- **A gate with no `gateFile`.** A client that reads an AppVersion must accept a gate with no `gateFile` ([docs/upgrade.md](docs/upgrade.md#a-gate-with-no-gatefile)).
- **Nookku 1.1.0.** The Nookku data image of v0.7.4 has Nookku 1.1.0. The upgrade does not change `nookku.image` ([docs/upgrade.md](docs/upgrade.md#nookku-110-in-the-data-image)).
- **Workspace restart.** The default Workspace image and the harness installer image are the images of v0.7.4. Each running Workspace pod with no `spec.image` or with a harness starts again one time after the upgrade. The home PVC stays ([docs/upgrade.md](docs/upgrade.md#the-workspace-restart-of-v074)).

### Apps

- The page [docs/app-database.md](docs/app-database.md) has the steps for an App that connects to a database in the cluster or at a fixed address outside the cluster, with the egress proxy. A kind test does the steps ([#642](https://github.com/mohanraj00/koodam/issues/642)).
- The evidence gate of an AppVersion can run several gate files and make its record from one Nookku release record (`spec.gate.nookku.releaseGates`). It can also add a content digest to the subject (`spec.gate.contentDigest`). `gateFile` is now optional, and a gate has exactly one of `gateFile` and `releaseGates` ([#640](https://github.com/mohanraj00/koodam/issues/640)).

### Gateway

- [docs/gateway.md](docs/gateway.md#an-embedding-model) shows an embedding model behind the gateway, with its price, its controls and its limits. A kind test covers the spend, the budget, the spend limit of a tenant and the model access of an embedding call ([#641](https://github.com/mohanraj00/koodam/issues/641)).

### Nookku

- Pin Nookku 1.1.0 in `internal/evidence/nookku.pin`, with the plugin hashes of the tag `v1.1.0` in `images/nookku/plugin.sha256`. The evidence gate tests and the Nookku data image use this pin. Nookku 1.1.0 keeps the gate result version 1 ([#639](https://github.com/mohanraj00/koodam/pull/639)).

## v0.7.3 (2026-12-03)

v0.7.3 is a patch release of v0.7.2. The API stays `v1beta1`, and the storage version of each CRD does not change. [Upgrade notes for v0.7.3](#upgrade-notes-for-v073) lists the changes that need a step, and [docs/upgrade.md](docs/upgrade.md#upgrade-to-v073) has the steps.

### Upgrade notes for v0.7.3

- **The model registry keys.** The items of `gateway.bundled.litellm.modelList` and the new value `gateway.models` can have the registry keys `version`, `namespaces`, `retireAfter` and `download`. With no registry key, the chart renders the same objects as v0.7.2, apart from the version and the images. If a `modelList` item already has a key with one of these names, the chart now reads it as a registry key ([docs/upgrade.md](docs/upgrade.md#the-model-registry)).
- **New condition reasons.** The controller can write `ModelNotPermitted` and `ModelRetired` for an Agent, a Workspace, a TestKey and an AppVersion. A client that reads the condition reasons must accept them ([docs/upgrade.md](docs/upgrade.md#the-model-registry)).
- **The models of a live gateway key.** The controller reads the models of a live key from the gateway, not from the Secret annotation. After a start, it reads the gateway one time for each live key. If the gateway is not available, the reconcile of a running Agent tries again with a backoff ([docs/upgrade.md](docs/upgrade.md#the-models-of-a-live-gateway-key)).
- **The model file server.** `modelFiles.enabled` is `false` by default. To enable it, make the signing key Secret and the files volume first ([docs/upgrade.md](docs/upgrade.md#the-model-file-server)).
- **Workspace restart.** The default Workspace image and the harness installer image are the images of v0.7.3. Each running Workspace pod with no `spec.image` or with a harness starts again one time after the upgrade. The home PVC stays ([docs/upgrade.md](docs/upgrade.md#the-workspace-restart-of-v073)).

### Gateway

- The model registry: the chart keys `version`, `namespaces` and `retireAfter` on the items of `gateway.bundled.litellm.modelList`, and `gateway.models` for an existing gateway. The controller refuses a key for a model that is not permitted in the namespace (`ModelNotPermitted`) or that is retired (`ModelRetired`), for an Agent, a Workspace, a TestKey and an AppVersion. At `retireAfter`, it removes the model from each live key ([#408](https://github.com/mohanraj00/koodam/issues/408)).
- The controller reads the models of a live gateway key from the gateway, not from the `koodam.dev/gateway-models` annotation of the run Secret, which a namespace user can change. The model retirement timers use the models of the key, with one time value for each check ([#632](https://github.com/mohanraj00/koodam/issues/632), [#631](https://github.com/mohanraj00/koodam/issues/631)).
- Downloadable model files: the registry key `download` (`digest`, `size`, `format`, `license`), the model file server `cmd/model-files` with a signed manifest for each namespace (`modelFiles.enabled`, default `false`), and the reference client `koodam model fetch`. The client checks the signature, the namespace, the expiry, the size and the SHA-256 digest, and gives a typed reason for each failed check ([#623](https://github.com/mohanraj00/koodam/issues/623)).
- `koodam model fetch` keeps the query of the `--server` and `--mirror` addresses, for example `?token=<value>`, when it adds a route ([#635](https://github.com/mohanraj00/koodam/issues/635)).

### Operations page

- The operations page uses the mugham UI kit v1.1.0. The embedded kit keeps the same 127 files, and 6 of them change. `mugham.pin.json` pins the new value of the release asset and of each file. The page does not use the actions, the offline queue or the thread of the kit, so no step of the kit upgrade applies. The pin steps of `internal/opspage/README.md` verify the build provenance attestation of the asset ([#637](https://github.com/mohanraj00/koodam/pull/637)).

### Build and CI

- The gate rerun workflow does not hold a runner for a gate run that is still in the queue. It skips a run that has not started, waits at most 180 seconds for a run in progress and 420 seconds in total, and runs one job for each PR. The file is a copy of `docs/gates-rerun.yml` of mohanraj00/.github ([#627](https://github.com/mohanraj00/koodam/pull/627)).

### Docs

- Add the results of the Workspace session test on Civo for v0.7.1 in `docs/results/`, and a link to them in [docs/cloud-test.md](docs/cloud-test.md) ([#629](https://github.com/mohanraj00/koodam/pull/629)).
- Add T15 to [docs/threat-model.md](docs/threat-model.md): a client runs a changed or retired model file ([#623](https://github.com/mohanraj00/koodam/issues/623)).

## v0.7.2 (2026-12-01)

v0.7.2 is a patch release of v0.7.1. The API stays `v1beta1`, and the storage version of each CRD does not change. [Upgrade notes for v0.7.2](#upgrade-notes-for-v072) lists the changes that need a step, and [docs/upgrade.md](docs/upgrade.md#upgrade-to-v072) has the steps.

### Upgrade notes for v0.7.2

- **The hard egress byte limit of a SpendBudget.** The new fields `spec.egressBytesPerRun` and `spec.egressAtCap` are optional. With none of the new fields, the ledger does not change. `helm upgrade` changes the SpendBudget CRD. If you apply the CRDs without the chart, apply the SpendBudget CRD before the new controller starts ([docs/upgrade.md](docs/upgrade.md#the-spendbudget-crd)).
- **The `--replicas` argument of the egress proxy.** The chart gives the proxy `--replicas` from `egressProxy.replicas`. For a SpendBudget with `egressBytesPerRun`, each proxy pod applies the cap of a run divided by this count. Change the count of the proxy pods only with `egressProxy.replicas`, not with a scale of the Deployment ([docs/upgrade.md](docs/upgrade.md#the-egress-proxy)).
- **Workspace restart.** The default Workspace image and the harness installer image are the images of v0.7.2. Each running Workspace pod with no `spec.image` or with a harness starts again one time after the upgrade. The home PVC stays ([docs/upgrade.md](docs/upgrade.md#the-workspace-restart)).
- **The bundled gateway.** With `values-bundled.yaml`, the LiteLLM pod gets an init container and starts again one time after the upgrade ([docs/upgrade.md](docs/upgrade.md#the-bundled-gateway)).

### Spend budgets

- The egress proxy counts the egress bytes of a run during the copy. It refuses a new connection of a run at the cap while an older connection is still open ([#610](https://github.com/mohanraj00/koodam/pull/610)).
- A SpendBudget can make the egress byte limit a hard limit: `egressBytesPerRun` reserves the egress bytes of each run at admission, and `egressAtCap: Close` closes the open connections of a run at the cap. The egress proxy gets the argument `--replicas`, and each replica applies `cap / N` to a run under the hard limit ([#599](https://github.com/mohanraj00/koodam/issues/599), [#612](https://github.com/mohanraj00/koodam/pull/612)).

### Workspaces

- The Codex wrapper adds `--no-daemon` when the command opens the Codex screen. Thus the screen uses its embedded server, and it does not start the Codex background server, which updates itself with no installer check ([#595](https://github.com/mohanraj00/koodam/issues/595)).
- [docs/workspaces.md](docs/workspaces.md) gives the egress hosts of each harness install and a Profile example, and the installer adds a hint with the host and the port to an `EOF` before the response ([#619](https://github.com/mohanraj00/koodam/issues/619)).
- [docs/workspaces.md](docs/workspaces.md) gives the git identity steps for a Workspace pod (`git config --global` in the home PVC) and an Errors row for `Author identity unknown` ([#625](https://github.com/mohanraj00/koodam/issues/625)).

### Chart

- Write `--egress-proxy-namespace` and `--egress-proxy-pod-labels` in the controller Deployment when `egressProxy.enabled` is true, also with `apps.enabled: false`. Before, the controller of this combination did not start, because `--egress-proxy-totals-port` needs the 2 flags ([#616](https://github.com/mohanraj00/koodam/issues/616)).
- The LiteLLM pod of the bundled gateway has the init container `wait-for-postgres`. It runs `pg_isready` on the PostgreSQL Service until the server accepts TCP connections, so the LiteLLM migration does not start during the first PostgreSQL init and does not stop each restart with Prisma P3009 ([#618](https://github.com/mohanraj00/koodam/issues/618)).

### Evidence gate

- The seam test of the approval source pins Entelos v1.1.0 (commit 742bd142). The signed record vectors have the same bytes as at v1.0.0, so the copy in testdata does not change ([#626](https://github.com/mohanraj00/koodam/pull/626)).

### Docs

- Add [docs/batch-runs.md](docs/batch-runs.md): a batch run as an Agent with the egress proxy, the zone rule and a `SpendBudget` with `egressBytes`, the smallest model and budget, and the placement of Agent pods. The e2e spec "Batch run" tests it on kind ([#600](https://github.com/mohanraj00/koodam/issues/600)).

## v0.7.1 (2026-12-01)

v0.7.1 is a patch release of v0.7.0. The API stays `v1beta1`, and the storage version of each CRD does not change. [Upgrade notes for v0.7.1](#upgrade-notes-for-v071) lists the changes that need a step, and [docs/upgrade.md](docs/upgrade.md#upgrade-to-v071) has the steps.

### Upgrade notes for v0.7.1

- **The egress byte limit of a SpendBudget.** The new field `spec.egressBytes` is optional. With no `egressBytes`, the ledger does not change. The limit is not exact: each proxy pod applies the cap of a run, and a connection that is open at the cap continues ([#599](https://github.com/mohanraj00/koodam/issues/599) makes it a hard limit). The chart adds the proxy port `egressProxy.totalsPort` (8082), a `tokenreviews` grant for the proxy ServiceAccount and a projected token for the controller. `helm upgrade` changes the SpendBudget CRD and starts the proxy pods and the manager pod again.
- **Refused pod template claims.** The pod template check refuses a claim name of the form `home-<name>-0`, and an existing PersistentVolumeClaim that a Koodam object owns or labels. Before the upgrade, find the Agent, Workspace and AppVersion templates that use such a claim ([docs/upgrade.md](docs/upgrade.md#refused-pod-template-claims)).
- **Workspace restart.** The default Workspace image is the image of v0.7.1, with the `~/.codex` fix. Each running Workspace pod with no `spec.image` starts again one time after the upgrade. The home PVC stays ([docs/upgrade.md](docs/upgrade.md#the-workspace-image)).
- **Nookku 1.0.0.** The evidence gate and the Nookku data image pin Nookku 1.0.0. For the new verdict `inconclusive`, the gate sets the condition `Evidence` to `False` with the new reason `Inconclusive`. If a tool reads the reasons of the condition `Evidence`, add this reason to it.
- **SSH entries.** `koodam ssh setup` writes a new form of the host entry. Run `koodam ssh setup` again for each Workspace to get the `KUBECONFIG` path or the `--max-upload-rate` flag in the entry ([docs/upgrade.md](docs/upgrade.md#ssh-entries)).

### Evidence gate

- Pin Nookku 1.0.0 in `internal/evidence/nookku.pin`, with the plugin hashes of the tag `v1.0.0` in `images/nookku/plugin.sha256`, including the new files `hook-hashes.json` and `hooks/register.test.ts`. The seam test adds the gate case `outside_failure_retried` of 1.0.0, and `seam_case.py` writes the key `outside_failures`. The report parser accepts the new verdict `inconclusive` (exit code 3). The gate then sets the condition `Evidence` to `False` with the new reason `Inconclusive`, a terminal stop with no record ([#596](https://github.com/mohanraj00/koodam/issues/596)).

### Spend budgets

- Add the optional limit `spec.egressBytes` and the field `status.egressBytes` to the SpendBudget, in `v1alpha1` and `v1beta1`. With no `egressBytes`, the ledger does not change ([#197](https://github.com/mohanraj00/koodam/issues/197)).
- The egress proxy counts the bytes of each Agent run in the 2 directions. At the cap of the run, it refuses each new connection of the run with the reason `EgressBytesCap`. The open connections continue.
- The controller reads the total of a run from the private totals port of each proxy pod at the revoke, and adds it to the period. If a proxy pod is not ready, the revoke tries again for 5 minutes after the end of the run. Then the controller counts the ready proxy pods and records the Warning event `EgressTotalsPartial`. The new chart value is `egressProxy.totalsPort` (8082).
- A proxy pod keeps the total of a run while a pod of the run exists, and for 24 hours after the last pod of the run ends.
- The proxy ServiceAccount gets `create` on `tokenreviews`, to check the token of the controller on the totals port. The controller gets a projected token for the audience `koodam-egress-proxy`.
- Spans get the fields `runID` and `runBytes`. The span version stays 2.

### Workspaces

- The Workspace gives `~/.codex` mode 700 also on volumes that apply fsGroup ([#588](https://github.com/mohanraj00/koodam/issues/588)).
- The pod template check refuses a claim name of the form `home-<name>-0`, and an existing PersistentVolumeClaim that a Koodam object owns or labels, for example the home claim of a different Workspace. The controller role adds the verb `get` on `persistentvolumeclaims` ([#564](https://github.com/mohanraj00/koodam/issues/564)).
- `koodam ssh setup` writes the `KUBECONFIG` path, made absolute, into the SSH entry when `--kubeconfig` is empty and `KUBECONFIG` has exactly 1 path. Thus the entry works in a shell or a desktop app with no `KUBECONFIG`. If `KUBECONFIG` has more than 1 path, the command prints a warning that tells you to give `--kubeconfig` ([#593](https://github.com/mohanraj00/koodam/issues/593)).
- `koodam tunnel` and `koodam ssh setup` get the optional flag `--max-upload-rate`. It limits the upload rate of the tunnel for a cluster that closes the port-forward at a fast upload. The default is no limit ([#594](https://github.com/mohanraj00/koodam/issues/594)).

### Tests

- The external e2e mode deletes the Agents of its run at the end of the suite, and stops at the start if `koodam-e2e` has Agents. A second run on the same cluster now passes ([#589](https://github.com/mohanraj00/koodam/issues/589)).

### Docs

- Add the results of the public cloud test on Civo for v0.7.0 in `docs/results/`, and a link to them in [docs/cloud-test.md](docs/cloud-test.md) ([#590](https://github.com/mohanraj00/koodam/pull/590)).

### Build and CI

- Update `azure/setup-helm` from 5.0.1 to 5.1.0 in the CI and release workflows ([#577](https://github.com/mohanraj00/koodam/pull/577)).

## v0.7.0 (2026-11-30)

The API is `v1beta1`, and [docs/compatibility.md](docs/compatibility.md) has the promise. `v1alpha1` is served and deprecated. The App parts are off by default. [Upgrade notes for v0.7.0](#upgrade-notes-for-v070) lists the changes that need a step before the upgrade, and [docs/upgrade.md](docs/upgrade.md) has the steps. [Known limits of v0.7.0](#known-limits-of-v070) lists the open limits.

### Upgrade notes for v0.7.0

- **The v1beta1 API.** The API server serves `core.koodam.dev/v1alpha1` and `v1beta1`, and stores `v1beta1`. Your `v1alpha1` manifests and clients continue to work, and each `v1alpha1` request gets a deprecation warning. The 7 core CRDs are now chart templates, so `helm upgrade` changes them. The chart also installs the conversion webhook, in the Deployment `<release>-conversion` with 2 replicas. Do the 3 steps of [docs/upgrade.md](docs/upgrade.md): adopt the CRDs, upgrade the chart, and move the stored objects to `v1beta1` with `hack/migrate-storage.sh`. 2 fields have a different form in `v1beta1`: `TestKey.spec.testID` has the name `spec.testRunID`, and `plugins` of a harness is a set of at most 8 preset names ([#511](https://github.com/mohanraj00/koodam/issues/511), [#300](https://github.com/mohanraj00/koodam/issues/300)).
- **Breaking: the customer ID of a tenant.** The gateway customer ID of a TenantQuota is now `<namespace>/<label>`. After the upgrade, each TenantQuota gets a new gateway customer, and its spend and request counts of the current period start at 0. Delete the old customers with the raw label in the gateway (see [docs/tenants.md](docs/tenants.md#upgrade-from-v060)). Before the upgrade, check the raw labels that contain a slash ([#579](https://github.com/mohanraj00/koodam/issues/579)). With `apps.claimCheck.tenantToken=false`, the app must send `<namespace>/<label>` as the customer ID. The raw label is no longer counted for a TenantQuota. The default (`tenantToken=true`) does not change, because the proxy sets the ID. [docs/upgrade.md](docs/upgrade.md#gateway-customers-of-tenantquota) has the step ([#553](https://github.com/mohanraj00/koodam/issues/553)).
- **Workspace restart.** Each Workspace pod uses its own ServiceAccount `workspace-<name>`, with no grant and no token mount. After the upgrade, each running Workspace pod starts again one time. The home PVC stays. A pod template that refers to `koodam-login`, `*-gateway` or `*-ssh-host`, or that projects a ServiceAccount token, is now refused for each kind. Find such templates before the upgrade ([docs/upgrade.md](docs/upgrade.md#workspace-pods-start-again), [#556](https://github.com/mohanraj00/koodam/issues/556), [#557](https://github.com/mohanraj00/koodam/issues/557)).

### Agents

- Add the Go types of the `v1beta1` API. They are a copy of the `v1alpha1` types, with the field `TestKey.spec.testRunID` and a set of preset names for the `plugins` of a harness ([#515](https://github.com/mohanraj00/koodam/pull/515)).
- Convert each of the 10 kinds between `v1alpha1` and `v1beta1`. A preset name that `v1alpha1` cannot hold goes into the annotation `core.koodam.dev/conversion-data` and comes back at the next conversion ([#516](https://github.com/mohanraj00/koodam/pull/516)).
- Add the binary `/conversion` to the manager image. It serves the conversion webhook, with a body limit of 64 MiB and 4 fixed failure reasons that show no object data ([#530](https://github.com/mohanraj00/koodam/pull/530)).
- Serve and store `v1beta1`, with `v1alpha1` served and deprecated. Only the Agent, the Workspace and the TestKey use the webhook. The other 7 kinds have the same schema in the 2 versions, so a Hold, an ApprovalRecord and a SpendBudget do not depend on the webhook ([#531](https://github.com/mohanraj00/koodam/pull/531)).
- Raise the memory limit of the conversion webhook from 512Mi to 1Gi, and set the Go memory limit from it ([#546](https://github.com/mohanraj00/koodam/pull/546)).
- The controllers, the CLI, the spend API and the examples use `v1beta1`. The CLI still accepts a `v1alpha1` Agent manifest as input ([#544](https://github.com/mohanraj00/koodam/pull/544)).
- The Agent ingress admission guard matches `v1beta1` Agents. It stays dormant, and no install path applies it ([#570](https://github.com/mohanraj00/koodam/pull/570)).
- Add the upgrade test from the v0.6.0 release. `make test-upgrade` installs v0.6.0 on kind, makes one `v1alpha1` object of each kind, upgrades to the new tree with the steps of `docs/upgrade.md`, and checks the objects in the 2 versions ([#534](https://github.com/mohanraj00/koodam/pull/534)).
- CI runs the upgrade test in the job "Upgrade test on kind" for each code PR. A new test shows that a stopped conversion webhook fails closed: a read, an update and a create of a `v1alpha1` Agent fail, and the stored `v1beta1` Agent stays the same ([#586](https://github.com/mohanraj00/koodam/pull/586)).
- Add the [compatibility statement](docs/compatibility.md) of the beta API: the API versions, the removal steps of `v1alpha1`, the promise of `v1beta1` and the other surfaces ([#578](https://github.com/mohanraj00/koodam/pull/578)).
- Use `v1beta1` in the docs and in the sample manifests. The 8 sample files of `config/samples` have the names `core_v1beta1_*.yaml` ([#551](https://github.com/mohanraj00/koodam/pull/551)).
- The README is short and has a quickstart on kind with the mock model, with no model key. Each public operation has its own page, with the typed errors ([#521](https://github.com/mohanraj00/koodam/pull/521)).
- A Profile has the optional field `spec.egress.allowHosts`. If the field is set, the egress proxy refuses each host that is not in the list for the pods of the bound namespaces, with the span reason `EgressHostNotAllowed`. An entry is an exact host or a `*.` suffix, with an optional port, and a list has at most 64 entries. An empty list refuses each host. If the field is absent, egress does not change. The proxy now also refuses the Kubernetes API service address and its own answer address ([#520](https://github.com/mohanraj00/koodam/issues/520), [#552](https://github.com/mohanraj00/koodam/pull/552)).
- The Agent controller returns a fixed-text error for a gateway error, so the text of a gateway answer does not go to the manager log ([#392](https://github.com/mohanraj00/koodam/issues/392)).
- The spend API refuses a log window that is larger than the read limit with the status 422 and a typed problem. Before, it could return a partial first line ([#487](https://github.com/mohanraj00/koodam/issues/487)).
- The spend API limits the open watches of each caller to 10. A watch checks the token and the access again every 1 min, and ends with the reason `accessEnded` or `accessCheckFailed` ([#490](https://github.com/mohanraj00/koodam/issues/490)).
- While the live watch is open, the operations page reads the log again every 30 s after a log error ([#505](https://github.com/mohanraj00/koodam/issues/505)).
- The operations page uses the mugham UI kit v1.0.0. The embedded kit has 127 files from the release asset, and `mugham.pin.json` pins each one. The 3 new files are the service status strip, its contract and the service action handler, which the kit entry points import. The page makes each fill with the `fill` helper or `createKit`, so each fill gets the contract version `1.0.0` of the kit. Kit controls are 32 CSS pixels with a mouse and 44 CSS pixels on a touch screen, and each table column takes the width of its text ([#582](https://github.com/mohanraj00/koodam/pull/582)).
- The e2e suite has an external cluster mode (`E2E_EXTERNAL=1`) for the public cloud test. It pulls the release chart and refuses to run if the kube context is not `E2E_CONTEXT`. [docs/cloud-test.md](docs/cloud-test.md) has the steps ([#583](https://github.com/mohanraj00/koodam/pull/583)).
- Add the security record of the v0.7.0 release candidate in `docs/security/`. It has 17 findings: 1 P1, 5 P2 and 11 P3. No P0 or P1 finding is open ([#584](https://github.com/mohanraj00/koodam/pull/584)).

### Approvals

- An approval expiry is final only for a valid human decision. A signed decision with a kind or a disposition that is not valid now gets `NotVerified`, and the run waits ([#503](https://github.com/mohanraj00/koodam/issues/503)).
- An accept that was decided after the end of `waitSeconds` gets `ApprovalTimeout`, also if the manager was down at the deadline ([#502](https://github.com/mohanraj00/koodam/issues/502)).
- The approval check does not apply again to a run whose Job exists, so a late check cannot stop a run that started ([#495](https://github.com/mohanraj00/koodam/issues/495)).
- The approval seam uses the Entelos tag `v1.0.0`. The signed record check accepts the kind `suspension` ([#543](https://github.com/mohanraj00/koodam/pull/543)).

### Incident controls

- A quarantine now keeps its pods at an eviction and at a change of their spec. The controller makes a PodDisruptionBudget for the pods, and the quarantine policy of the chart protects the budget and the spec of a quarantined pod. The manager role gets `get`, `create`, `patch` and `delete` on `poddisruptionbudgets` ([#459](https://github.com/mohanraj00/koodam/issues/459)).
- A stop now also deletes the Job of an Agent and the Deployment of an AppVersion that lost their owner reference. The controller deletes them after it blocks the key ([#479](https://github.com/mohanraj00/koodam/issues/479)).

### Workspaces

- Each Workspace pod uses its own ServiceAccount `workspace-<name>`, with no grant and no token mount. The Workspace owns the ServiceAccount. The shared pod template check refuses the Secrets `koodam-login`, `*-gateway` and `*-ssh-host` and a projected ServiceAccount token, for Agent, Workspace and AppVersion. See the upgrade notes ([#556](https://github.com/mohanraj00/koodam/issues/556), [#557](https://github.com/mohanraj00/koodam/issues/557)).

### Apps

- The gateway customer ID of a TenantQuota is now `<namespace>/<label>`. The oldest TenantQuota of a label wins only in its own namespace, so two namespaces with the same label each get their own limits and no `DuplicateTenant`. See the upgrade notes ([#553](https://github.com/mohanraj00/koodam/issues/553)).
- The manager refuses an `ipBlock` peer of `--app-api-server-egress` that is a loopback, link-local, unspecified, multicast or cloud metadata address. A cluster that has such a rule now fails at the manager start ([#501](https://github.com/mohanraj00/koodam/issues/501)).

### Nookku preset

- `harness.plugins` is a list of preset names, and a fixed table in the controller gives the behavior of each preset. The table has one entry, `nookku`, with the behavior of v0.6.0. An unknown name gives a fixed message that does not show the name ([#544](https://github.com/mohanraj00/koodam/pull/544)).

### Known limits of v0.7.0

- An old gateway record with the new customer ID keeps its old limits until the next change of the TenantQuota. A v0.6.0 raw label that contains a slash, for example `shop/acme`, can have the same ID as a new customer. Before the upgrade, check the raw labels that contain a slash. If a collision exists after the upgrade, change the spec of that TenantQuota, and the controller applies the spec limits ([#579](https://github.com/mohanraj00/koodam/issues/579)).
- The use of the current period of a TenantQuota starts at 0 when its customer ID changes ([#580](https://github.com/mohanraj00/koodam/issues/580)).
- Koodam reads version 1 of the gate result of Nookku, and the agreement on its contract is open ([#548](https://github.com/mohanraj00/koodam/issues/548)).
- With the signed claim check on, the gate pod has no claim, so each gate message gets a refusal and the gate gives `Evidence=False/Failed` ([#354](https://github.com/mohanraj00/koodam/issues/354)).
- Each pod of an App has its own token bucket, so a tenant can get one request from each pod at one time ([#428](https://github.com/mohanraj00/koodam/issues/428)). The request limit of a tenant comes from a read of the gateway count at an interval, so a tenant can go past it until each pod has the quota mark ([#429](https://github.com/mohanraj00/koodam/issues/429)).
- The zone placement policy refuses a list of placements. A cluster with nodes of 2 zones also needs a control of the cluster ([#433](https://github.com/mohanraj00/koodam/issues/433)).
- A Workspace with no `spec.gateway` that is deleted before the reconcile of its quarantine can lose its pod ([#470](https://github.com/mohanraj00/koodam/issues/470)).
- An object that got the label `koodam.dev/quarantine` before the install of the quarantine policy keeps the label, and no user can remove it or delete the object ([#483](https://github.com/mohanraj00/koodam/issues/483)). Only the chart installs the quarantine policies. An install with kustomize does not have them.
- The controller checks an approval record offline, so it cannot see a later reject or a suspension at the issuer ([#364](https://github.com/mohanraj00/koodam/issues/364)).
- The chart does not deploy `spend-api`. Run its image in your own Deployment.

## v0.6.0 (2026-11-27)

The API is `v1alpha1` and can change between tags. The App parts are off by default. [Upgrade notes for v0.6.0](#upgrade-notes-for-v060) lists the changes that need a step before the upgrade. [Known limits of v0.6.0](#known-limits-of-v060) lists the open limits.

### Upgrade notes for v0.6.0

- **Workspace SSH ingress.** The Workspace NetworkPolicy permits SSH ingress only from the peers in the new chart value `workspace.networkPolicy.sshFrom`. The default is no peer. `koodam ssh`, `koodam tunnel` and port-forwards do not change. If a pod connects to port 2222 of a Workspace directly, add it to `sshFrom` before the upgrade ([#412](https://github.com/mohanraj00/koodam/issues/412)).
- **Python for Nookku.** The Nookku plugin now needs Python 3.11 or later. Before the upgrade, make sure that each image that runs the Nookku plugin has Python 3.11 or later ([#478](https://github.com/mohanraj00/koodam/issues/478)).
- **Spend API identity.** The new run paths of the spend API need more access for the server identity: `get` on `agents` and `jobs`, `list` on `pods`, `get` on `pods/log` and `watch` on `agents`. If you run `spend-api` with your own Role, add these rules before the upgrade ([#399](https://github.com/mohanraj00/koodam/issues/399)).
- **AppVersion replicas.** `spec.replicas` of an AppVersion has no default now, so the API server does not write `replicas: 1` on a new AppVersion. A version with no `replicas` and no `scale` still has 1 pod. You cannot set `replicas` and `scale` together. An AppVersion from v0.5.0 has `replicas: 1` in its spec: to add `scale` to it, remove `replicas` in the same change ([#196](https://github.com/mohanraj00/koodam/issues/196)).

### Agents

- Add `GET /v1/runs/{namespace}/{name}` to the [spend API](docs/spend-api.md#read-one-run). It gives one run with the Agent status conditions, the run Job and its pods. In the viewer mode, the server checks the access to the namespace of the path only. The server identity needs `get` on `agents`, `get` on `jobs` and `list` on `pods` ([#399](https://github.com/mohanraj00/koodam/issues/399)).
- Redact the condition messages of the run path with a fixed pattern list: private keys, JSON Web Tokens, `sk-` keys, GitHub, AWS and Slack tokens, SHA-256 values, `Authorization` values, URL logins and the values of credential fields. Each pattern has a test. [docs/spend-api.md](docs/spend-api.md#redaction) lists the patterns ([#399](https://github.com/mohanraj00/koodam/issues/399)).
- Add `GET /v1/runs/{namespace}/{name}/log` to the [spend API](docs/spend-api.md#read-the-log-of-a-run). It gives the last lines of the agent container, 200 by default and 1000 at most, with a byte limit. The server redacts each line with the same pattern list before the bytes leave the server. Only the viewer mode serves the path, and the caller also needs `get` on `pods/log` in the namespace. The server identity needs `get` on `pods/log` ([#399](https://github.com/mohanraj00/koodam/issues/399)).
- Add `GET /v1/runs/{namespace}/{name}/watch` to the [spend API](docs/spend-api.md#watch-a-run). It sends the Agent status of a run as server-sent events, with the redacted conditions. A test fails if a phase change takes 5 s or more to reach the client. A watch stops after 5 min, and a server has at most 100 open watches. The server identity needs `watch` on `agents` ([#399](https://github.com/mohanraj00/koodam/issues/399)).
- The operations page shows the Job, the pods, the status conditions and the last 200 log lines of a run. A live watch shows a new phase with no reload ([#399](https://github.com/mohanraj00/koodam/issues/399)).
- The operations page uses the mugham UI kit v0.7.0. The embedded kit has 124 files from the release asset, and `mugham.pin.json` pins each one ([#464](https://github.com/mohanraj00/koodam/pull/464)).

### Approvals

- Add the API of an Agent that waits for a signed approval record before its Job starts. The Agent gets `spec.approval` with `waitSeconds`, which is immutable, the condition `Approval` with its reasons, `status.approval` with the request document and its subject digest for an approver integration, and `status.evidence`. The new namespaced `ApprovalRecord` type carries the signed decision: `spec.target` is the Agent name, `spec.signedRecord` has 1,000,000 bytes or fewer, and `spec.snapshotRecord` and `spec.manifest` have the 2 documents that bind the decision to the run. Its spec is immutable, and it has no authority fields. The Profile gets `spec.approval` with the key set, the expected `scope`, the expected `function` and the required `maxAgeSeconds`, so only the admin selects the trust and the expiry. The chart installs the CRD and the role `<release>-approvalrecord-creator`, which gives only `create`. The manager role gets `list` and `watch` on `approvalrecords`. No controller checks an approval record in this change. Thus the Agent controller does not start an Agent with `spec.approval`: the run waits, with no key and no pod ([#246](https://github.com/mohanraj00/koodam/issues/246)).
- The Agent controller holds the Job of an Agent with `spec.approval` until the condition `Approval` is `True`. A paused run has no key, no finalizer and no pod. The controller computes the subject of the run: the SHA-256 of the request document `koodam.dev/approval-request/v1`, with the namespace, the Agent name, the UID, the SHA-256 of the spec and an empty grant. It writes the document and the subject to `status.approval`, where an approver integration reads them. It verifies each `ApprovalRecord` of the Agent with the key set, the scope and the function of the Profile, and writes an accept or a reject to `status.evidence`. A signed reject (`Denied`), a decision that is older than `maxAgeSeconds` or a check at or after the `until` date (`Expired`), a Profile with no `spec.approval` (`NoKeySet`) and the end of `waitSeconds` (`ApprovalTimeout`) stop the run. Each other refusal keeps the run paused, so a writer with no signing key cannot stop a run. One check reads 64 records of an Agent at most. In this change, the decision must name the subject in its `snapshot_ref`. The check of the snapshot record and of the manifest is not built ([#246](https://github.com/mohanraj00/koodam/issues/246)).
- Bind a signed approval decision to the run with a chain of exact hashes. The manifest of the `ApprovalRecord` must have one item `request` with the subject of the run, the snapshot record must name the plain SHA-256 of the manifest in a `content` candidate with the scope of the Profile, and the decision must name the record reference of the snapshot. The controller checks the binding before the dates and the disposition, so a signed decision of a different run cannot stop a run. The tests use a static fixture set of the signed record protocol at the pinned tag `v0.7.0`, with an accept chain and a reject chain. The CI job `seam` checks out the tag, fails if the tag is not on the pinned commit or the signed record vectors have a different SHA-256, and compares the copy of the vectors with the source file. [docs/evidence-gate.md](docs/evidence-gate.md#paused-runs-190-and-246) has the design, and [docs/threat-model.md](docs/threat-model.md) has the threat ([#246](https://github.com/mohanraj00/koodam/issues/246)).

### Incident controls

- A quarantine now protects the workload and its children: the controller adds the label `koodam.dev/quarantine`, and 2 admission policies of the chart refuse the delete of a quarantined object and a change of the koodam labels of a pod. The manager role gets `patch` on `pods` and on `persistentvolumeclaims`, to add and remove the label ([#452](https://github.com/mohanraj00/koodam/issues/452)).
- The egress proxy writes the quarantine control spans in the order of the state changes ([#453](https://github.com/mohanraj00/koodam/issues/453)).
- A Workspace that is deleted before the reconcile of its quarantine now stays, with its StatefulSet and its pod, until the release of the Hold ([#454](https://github.com/mohanraj00/koodam/issues/454)).
- A `Quarantine` Hold on a Profile is now `Quarantined` only if the install of each bound namespace has the egress proxy. The new field `status.namespaces` of the Hold has the record of each namespace ([#455](https://github.com/mohanraj00/koodam/issues/455)).

### Workspaces

- **Changed from v0.5.0.** The Workspace NetworkPolicy permits SSH ingress only from the peers in the new value `workspace.networkPolicy.sshFrom`. The default is no peer. `koodam ssh` and port-forwards do not change. If a pod connects to a Workspace directly, add it to `sshFrom` before the upgrade ([#412](https://github.com/mohanraj00/koodam/issues/412)).
- The Workspace image puts the `nookku` command on the `PATH` of each SSH command and login shell ([#476](https://github.com/mohanraj00/koodam/issues/476)).

### Apps

- An AppVersion can have `template.rules` if the chart value `apps.apiServerEgress` gives the API server egress rules. The controller adds the rules to the NetworkPolicy of a version with `template.rules` only. The empty default keeps the refusal. The manager refuses a named, out-of-range or non-TCP port in an API server rule ([#340](https://github.com/mohanraj00/koodam/issues/340)).
- An AppVersion can scale on its load with `spec.scale`: `minReplicas`, `maxReplicas` and a CPU or pod metric. The controller makes one HorizontalPodAutoscaler for each version. A retiring version stays at its minimum. A pod metric needs a custom metrics adapter in the cluster. `spec.replicas` has no default now ([#196](https://github.com/mohanraj00/koodam/issues/196)).

### Nookku preset

- **Changed from v0.5.0.** The Nookku launcher gives the pinned lib to the child processes of Nookku, and stops a package in the current folder from replacing it. The Nookku plugin now needs Python 3.11 or later ([#478](https://github.com/mohanraj00/koodam/issues/478)).

### Known limits of v0.6.0

- A signed record for the run with a kind that is not human, or with a disposition that is not valid, can stop the run with `Expired` after its `until` date. The record must have a signature from a trusted key ([#503](https://github.com/mohanraj00/koodam/issues/503)).
- If the manager is down at the end of `waitSeconds`, an accept that comes after the end can start the run, and the run does not get `ApprovalTimeout` ([#502](https://github.com/mohanraj00/koodam/issues/502)).
- If the manager stops after it creates the Job and before it writes the status, the next approval check can stop the run that the Job started ([#495](https://github.com/mohanraj00/koodam/issues/495)).
- The controller checks an approval record offline, so it cannot see a later reject or a suspension at the issuer ([#364](https://github.com/mohanraj00/koodam/issues/364)).
- One caller of the spend API can open all 100 watches of a server. A watch does not check the token and the access again before its time limit of 5 min ([#490](https://github.com/mohanraj00/koodam/issues/490)).
- If the log lines of a run are long, the log path can give an older part of the log and not the newest lines ([#487](https://github.com/mohanraj00/koodam/issues/487)).
- An eviction of a quarantined pod, or a change of its spec, can stop the quarantined processes ([#459](https://github.com/mohanraj00/koodam/issues/459)). If a user removes the owner reference of a Job or a Deployment, a `Stop` Hold or the release of a quarantine blocks the key but does not delete that object ([#479](https://github.com/mohanraj00/koodam/issues/479)).
- A Workspace with no `spec.gateway` that is deleted before the reconcile of its quarantine can lose its pod ([#470](https://github.com/mohanraj00/koodam/issues/470)).
- An object that got the label `koodam.dev/quarantine` before the install of the quarantine policy keeps the label, and no user can remove it or delete the object ([#483](https://github.com/mohanraj00/koodam/issues/483)). Only the chart installs the quarantine policies. An install with kustomize does not have them.
- The API server egress rule of an App accepts a loopback, a link-local or a metadata address. Check the value of `apps.apiServerEgress` ([#501](https://github.com/mohanraj00/koodam/issues/501)).
- With the signed claim check on, the gate pod has no claim, so each gate message gets a refusal and the gate gives `Evidence=False/Failed` ([#354](https://github.com/mohanraj00/koodam/issues/354)).
- Each pod of an App has its own token bucket, so a tenant can get one request from each pod at one time ([#428](https://github.com/mohanraj00/koodam/issues/428)). The request limit of a tenant comes from a read of the gateway count at an interval, so a tenant can go past it until each pod has the quota mark ([#429](https://github.com/mohanraj00/koodam/issues/429)).
- The zone placement policy refuses a list of placements. A cluster with nodes of 2 zones also needs a control of the cluster ([#433](https://github.com/mohanraj00/koodam/issues/433)).
- The chart does not deploy `spend-api`. Run its image in your own Deployment.

## v0.5.0 (2026-11-27)

The API is `v1alpha1` and can change between tags. The App parts are off by default. [Known limits of v0.5.0](#known-limits-of-v050) lists the open limits.

### Agents

- Add the [read-only spend API](docs/spend-api.md) for Agent runs and spend by label. The binary `spend-api` serves `/v1/runs`, `/v1/spend` and `/v1/openapi.json` ([#397](https://github.com/mohanraj00/koodam/pull/397), [#393](https://github.com/mohanraj00/koodam/pull/393), [#394](https://github.com/mohanraj00/koodam/pull/394), [#395](https://github.com/mohanraj00/koodam/pull/395), [#396](https://github.com/mohanraj00/koodam/pull/396), [#398](https://github.com/mohanraj00/koodam/pull/398)).
- Export [Prometheus metrics](docs/metrics.md) for Agent counts, run time, spend and budgets
  ([#413](https://github.com/mohanraj00/koodam/pull/413)).
- Count the failed key blocks of each revoke in the metric `koodam_revoke_failures_total`, by the kind of the key owner. The chart value `metrics.serviceMonitor.enabled` adds an optional `ServiceMonitor` for the metrics Service. [docs/metrics.md](docs/metrics.md) lists each metric, and a test compares the list with the code ([#130](https://github.com/mohanraj00/koodam/issues/130)).
- Serve a read-only operations page from `spend-api` at `/`. A viewer mode checks each token with a TokenReview and shows only the namespaces where the viewer can list Agents. The page uses the pinned mugham kit, and [examples/operations-page](examples/operations-page/README.md) runs it with synthetic data ([#13](https://github.com/mohanraj00/koodam/issues/13)).
- Add the namespaced `SpendBudget` type with its CRD rules. It gives the Agent runs of a namespace a spend limit for each UTC day or month. The name must be `default`. The chart installs the CRD and a read-only viewer role, and it has no write role for users. No controller reads the type in this change. [docs/spend-budgets.md](docs/spend-budgets.md) has the API ([#420](https://github.com/mohanraj00/koodam/issues/420)).
- Apply the `SpendBudget` of a namespace to its Agent runs. The Agent controller keeps a ledger in the status: a run starts only if the settled spend and the reserved budgets of the period, with the run budget, are not more than the limit. A run that cannot start stays `Pending` with the reason `PeriodBudgetExceeded`, and it does not fail. It starts in the order of creation time when the budget has room or the period ends. A run with a budget of zero or less fails with the reason `Invalid`. The Agent status gets `budget`, the run budget that the key got. A rebuild of the ledger reads the Agents from the API server, and it keeps the budget of each active run past the maximum of 500 in `reserved`. A run with a key and no `status.budget` counts the full limit in a rebuild. A change of `spec.period` keeps the old spend if the old period overlaps the new period. In a namespace with a SpendBudget, a Pending run with a key hash and no `status.budget` fails with the reason `KeyBeforeLedger`. The manager gets `get`, `list` and `watch` on `spendbudgets` and `update` on their status ([#421](https://github.com/mohanraj00/koodam/issues/421)).
- Add `GET /v1/budgets` to the [spend API](docs/spend-api.md#list-budgets). It gives the `SpendBudget` ledger of each namespace of the caller: the current UTC period, the limit, the spend, the reserved budgets, the remaining budget and the waiting runs. The server identity needs `get` on `spendbudgets`. The operations page shows the budgets in a table ([#422](https://github.com/mohanraj00/koodam/issues/422)).
- Publish the spend-api image `ghcr.io/mohanraj00/koodam-spend-api` for each release tag. It is the `spend-api` target of the root `Dockerfile`, and CI builds it on each PR that changes the spend API or the operations page. [docs/spend-api.md](docs/spend-api.md#container-image) has the image ([#406](https://github.com/mohanraj00/koodam/issues/406)).

### Incident controls

- Add the cluster-scoped `Hold` type with its CRD rules: an incident control with the action `Stop` or `Quarantine` on an Agent, a Workspace, an App, an AppVersion or all the workloads of a Profile. The target, the action, the reason and the user are immutable, and `spec.release` can be set one time. The admission policy `koodam-hold` refuses a `spec.user` or a `spec.release.user` that is not the user of the request, a new Hold with a release, and the delete of a Hold with no release. The chart installs the CRD, the policy (with the name `<release>-hold`) and a read-only viewer role. [docs/holds.md](docs/holds.md) has the API ([#185](https://github.com/mohanraj00/koodam/issues/185)).

- The controller does the `Stop` action of a Hold. For an Agent, a Workspace, an AppVersion, an App or a Profile, it blocks the gateway key first and then stops the pods with the revoke path of the kind. A Workspace keeps its home PVC and starts again with a new key after the release. The owner of a workload cannot clear the stop. The Hold shows the condition `Held`, and the controller writes `events.k8s.io/v1` events on the workload and on the Hold. The controller role gets `get`, `list` and `watch` on Holds, `update` on `holds/status`, and `create` and `patch` on events. With two installs in one cluster, each manager stops the workloads of its own namespaces only ([#185](https://github.com/mohanraj00/koodam/issues/185)).

- The egress proxy does the `Quarantine` action of a Hold. It watches the Holds and the Profiles, and it is not ready until it reads them. It refuses each call of a quarantined pod with the reason `quarantined`, and it ends the open calls and tunnels of the pod when the quarantine starts. It writes a span of the new kind `control`, with the new optional field `by`, when a quarantine starts and ends. The span version stays 2. The proxy gets `get`, `list` and `watch` on `holds` and `profiles` in a new ClusterRole. [docs/holds.md](docs/holds.md#the-quarantine) has the limits ([#185](https://github.com/mohanraj00/koodam/issues/185)).

- The controller does the `Quarantine` action of a Hold. It blocks the gateway key, keeps the pods and the PVC, and adds the finalizer `koodam.dev/quarantine`, so a delete of the workload waits for the release. It removes `activeDeadlineSeconds` from the Job of a quarantined Agent. The release changes the quarantine to a stop. With no `--egress-proxy-ip`, the Hold shows `NoEgressProxy` and a Warning event. The manager role gets `update` on Jobs. If the App controllers do not run, a Profile Hold with an AppVersion in a bound namespace shows `Held=False` with the reason `AppsDisabled`. For this read, the manager role gets `get` and `list` on `appversions` also with `apps.enabled=false` ([#185](https://github.com/mohanraj00/koodam/issues/185)).

### Apps

- `docs/apps.md` describes a rotation of the gateway key of an App with a new version and the drain time, and a kind test shows no failed model call in a rotation of a 2-replica version ([#184](https://github.com/mohanraj00/koodam/issues/184)).
- **Changed from v0.4.0.** With a tenant claim (`apps.claimCheck.tenantClaim`), each model call of an App pod now needs the header `Koodam-Tenant-Token`. The claim check container gives this signed token to the app with each request of a tenant, and the app must send it with each model call. The egress proxy refuses a model call of an App pod with no valid token (status 403, with the typed reason in `Koodam-Reason`), and it sets the customer of the gateway call to the tenant of the token. Thus the code in an App pod cannot select the tenant of a model call. With this value on, each model call of an Agent pod or a Workspace pod gets the reserved customer `koodam-no-tenant`. No tenant can have this label: the claim check refuses a claim with it (`ReservedTenant`, 403), and the gateway client makes no customer limits for it. The new chart value `apps.claimCheck.tenantToken` (default `true`) sets this; `false` gives the behavior of v0.4.0. The proxy gets `get`, `list` and `watch` on `appversions` in each App namespace, to read the public key of the token from the status. [docs/tenants.md](docs/tenants.md#the-tenant-token) has the flow and the limits ([#415](https://github.com/mohanraj00/koodam/issues/415)).
- Add the namespaced `TenantQuota` type with its CRD rules. It gives one tenant label of the signed claim a request limit and a spend limit for each period, and a rate limit. The chart installs the CRD with `apps.enabled`. No controller reads the type in this change. [docs/tenants.md](docs/tenants.md) has the API ([#378](https://github.com/mohanraj00/koodam/pull/378)).
- Refuse a tenant in the claim check container with a typed reason: `UnknownTenant` (403), `TenantQuotaExceeded` (429) and `TenantRateLimited` (429, with `Retry-After`). The container reads the limits of the tenants from a file and keeps one token bucket for each tenant. The answer has the reason in the header `Koodam-Reason`, and the ingress span has it as its `outcome`. No controller writes the limits file in this change ([#379](https://github.com/mohanraj00/koodam/pull/379)).
- Add the gateway customer of a tenant label to the LiteLLM client: make the customer with a budget for each period and a rate, read its spend and its count of model calls in the current period, and delete it. Koodam owns one LiteLLM budget for each tenant label and changes no other budget. No controller calls this code in this change ([#380](https://github.com/mohanraj00/koodam/pull/380)).
- Add the TenantQuota controller. With `apps.enabled`, it makes the gateway customer of each tenant label, reads the spend and the requests of the current period each 30 seconds (`--tenant-usage-interval`), and writes them to the status. The condition `QuotaExceeded` has the reason `TenantQuotaExceeded` when the tenant is at a limit, and each change goes to the manager log. It is `Unknown` with the reason `RequestCountCapped` when the gateway stopped the count of the requests below the limit. Only the oldest `TenantQuota` of a tenant label has an effect. The App role gets rules for `tenantquotas` ([#382](https://github.com/mohanraj00/koodam/pull/382)). A `TenantQuota` cannot have the reserved label `koodam-no-tenant`: the API refuses it, and the controller gives an older object `Ready=False` with the reason `ReservedTenant` and makes no gateway call for it.
- Add the tenant token, which binds a model call of an App pod to the tenant of a request. With `--tenant-token-key-file`, the claim check container signs a token for the tenant of each request and gives it to the app in the header `Koodam-Tenant-Token`. The egress proxy code can accept a model call of an App pod only with a valid token of its AppVersion, and it then sets the customer header of the gateway call to the tenant of the token. A refusal has a typed reason: `TenantTokenNoKey`, `TenantTokenMissing`, `TenantTokenInvalid`, `TenantTokenExpired` or `TenantLabelNotASCII`. No controller makes the key and the proxy command does not read it in this change ([#415](https://github.com/mohanraj00/koodam/issues/415)).
- Add the tenant token key of an AppVersion. With the field `TenantToken` of the claim check configuration and a tenant claim, the controller makes a Secret with the private seed of an Ed25519 key for each AppVersion. Only the claim check container mounts the seed. The public key is in the new field `status.tenantTokenKey` of the AppVersion, and the controller writes it before a pod gets the seed. A pod template cannot use the name of the seed volume. No manager flag sets the field in this change ([#415](https://github.com/mohanraj00/koodam/issues/415)).
- Refuse the gateway key of an AppVersion in a model call of a different pod. With `--tenant-tokens`, the egress proxy reads the hash of the key from the status of each AppVersion. A model call with that key from a pod that is not a pod of the AppVersion gets the status `403` with `Koodam-Reason: AppKeyOutOfPod`. A call with more key texts than the proxy examines, or with headers, a query and a path that are together too long, or with a query value that has an escape that is not valid, gets `KeyScanLimit`. The check is defense in depth: [docs/tenants.md](docs/tenants.md#the-tenant-token) gives the key locations and the limits.
- Give each AppVersion pod the limits file of its tenants. With `apps.claimCheck.tenantClaim`, the controller writes the ConfigMap `kd-<version>-tenants` with each `TenantQuota` that applies to the App: the rate and the burst divided by the replicas of all the versions of the App with a weight, and the mark of a tenant at its quota. A change needs no new pods. The chart values `tenants.defaultQuota.rateLimit` and `tenants.refuseUnknown` set the limit or the refusal (`UnknownTenant`) of a tenant label with no `TenantQuota`, and `tenants.usageInterval` sets the read interval of the use ([#383](https://github.com/mohanraj00/koodam/pull/383)).
- Add `koodam usage --by tenant`. It shows the requests and the spend of each tenant of the Apps of a namespace in the current period, from the status of the `TenantQuota` objects, with a total line ([#384](https://github.com/mohanraj00/koodam/pull/384)).
- Add the chart values `zone.name`, `zone.namespaces` and `apps.sharedResources`, and the design file `docs/zones.md` ([#385](https://github.com/mohanraj00/koodam/pull/385)).
- Refuse a caller of a different zone in the claim check. With `apps.claimCheck.zoneClaim`, a request with a zone claim that is not `zone.name` gets the status 403 and the reason `ZoneMismatch`. `zone.requireClaim` also refuses a token with no zone claim. Each ingress span of an install with a zone has the field `zone` ([#386](https://github.com/mohanraj00/koodam/pull/386)).
- Refuse a model route of a different zone in the bundled gateway. An item of `gateway.bundled.litellm.modelList` can have a `zone`. With `zone.name`, the route list has only the items with no zone or with the zone of the install, and a call for a model name of a different zone gets the status 403 and the reason `RouteOutOfZone` ([#387](https://github.com/mohanraj00/koodam/pull/387)).
- Refuse an egress host of a different zone in the egress proxy. The chart value `zone.egressHosts` gives a zone to a host. A call to a host with a zone that is not `zone.name` gets a denied egress span with the reason `EgressOutOfZone`. If the list has a host of a different zone, a call to an IP address gets the same refusal. Each egress span of an install with a zone has the field `zone` ([#388](https://github.com/mohanraj00/koodam/pull/388)).
- Refuse a placement out of the zone at admission (`ZonePlacement`). With `zone.name`, a ValidatingAdmissionPolicy refuses an AppVersion with a node selector or a node affinity for a zone or a region that is not in `zone.topologyValues`, and an AppVersion that selects a node by its name. With `zone.storageClasses`, it also refuses a volume claim with a different storage class, and the home claim of a new Workspace gets the first class of the list ([#389](https://github.com/mohanraj00/koodam/pull/389)).
- Add the kind test of the tenants and the zones: 2 installs of the chart in one cluster, each with its own zone, one App and 2 tenants ([#391](https://github.com/mohanraj00/koodam/pull/391)).

### Nookku preset

- Give the init containers `koodam-nookku-python` and `koodam-nookku-files` fixed requests (10m CPU, 16Mi memory) and limits (100m CPU, 64Mi memory). The Python check also gets a `PATH` of the harness container from a ConfigMap key or a field of the pod. A `PATH` from a Secret or a resource is not copied, and [docs/nookku-preset.md](docs/nookku-preset.md) states the limits ([#371](https://github.com/mohanraj00/koodam/pull/371)).
- Build and push the Nookku data image `ghcr.io/mohanraj00/koodam-nookku` on each release tag, with the same tag rules as the controller image. The job summary shows the digest. Add the chart value `nookku.image`. If it is set, the chart passes `--nookku-image` to the controller, and the reference must have a digest. The default is empty, and then the chart passes no flag ([#372](https://github.com/mohanraj00/koodam/pull/372)).

### Evidence gate

- Pin Nookku 0.6.0 in `internal/evidence/nookku.pin`, with the plugin hashes of the tag `v0.6.0` in `images/nookku/plugin.sha256`. The seam test adds the 3 new gate cases of 0.6.0: a persona set, a second message that passes and a second message that is late. The report parser needs no change, because the verify program does not read the tests of `result.json` ([#377](https://github.com/mohanraj00/koodam/pull/377)).

### Gateway

- Add an optional guard hook to the bundled gateway for instructions in untrusted content (`gateway.bundled.guard`, off by default). It examines the tool replies and the documents of each model request with fixed rules, and it records, marks or blocks a match. It writes one log line with the policy version and a digest for each new block, and no content. It is a tripwire for known forms, not a defense. The [gateway guard](docs/gateway-guard.md) page lists what it cannot detect. The gateway `callbacks` setting is now a list ([#248](https://github.com/mohanraj00/koodam/issues/248)).
- With the guard on, the chart sets `allow_dynamic_callback_disabling: false`, so a request or a key cannot turn off a gateway hook. The hook examines a large block in pieces, so its memory does not grow with the block. `make guard-image-check` runs the hook in the pinned gateway image with docker ([#248](https://github.com/mohanraj00/koodam/issues/248)).

### Known limits of v0.5.0

- The AppVersion controller has no watch on NetworkPolicy. If a user deletes or changes the policy of a version or of a gate pod, the controller restores it at the next reconcile ([#359](https://github.com/mohanraj00/koodam/issues/359)).
- A valid signed approval record does not show that it is the current selection ([#364](https://github.com/mohanraj00/koodam/issues/364)).
- With the signed claim check on, the gate pod has no claim, so each gate message gets a refusal and the gate gives `Evidence=False/Failed` ([#354](https://github.com/mohanraj00/koodam/issues/354)).
- A foreground delete of a quarantined workload, or a direct delete of its pods, Job, StatefulSet or PVC, can still stop the quarantined processes. A finalizer cannot prevent it ([#452](https://github.com/mohanraj00/koodam/issues/452)).
- The egress proxy finds the pods of an Agent or a Workspace target by the pod labels `koodam.dev/agent` and `koodam.dev/workspace`. A user who can patch the pods can change these labels, and then the proxy does not refuse the calls of the pod ([#452](https://github.com/mohanraj00/koodam/issues/452)).
- If a user deletes a Workspace before the controller reconciles its quarantine, the Workspace can lose its pod while the Hold is active ([#454](https://github.com/mohanraj00/koodam/issues/454)).
- If a Profile binds the namespaces of 2 installs and only 1 install has the egress proxy, the Hold can show `Quarantined` while the pods of the other install still send calls out ([#455](https://github.com/mohanraj00/koodam/issues/455)).
- Each pod of an App has its own token bucket, so a tenant can get one request from each pod at one time ([#428](https://github.com/mohanraj00/koodam/issues/428)). The request limit of a tenant comes from a read of the gateway count at an interval, so a tenant can go past it until each pod has the quota mark ([#429](https://github.com/mohanraj00/koodam/issues/429)).
- The zone placement policy refuses a list of placements. A cluster with nodes of 2 zones also needs a control of the cluster ([#433](https://github.com/mohanraj00/koodam/issues/433)).
- The chart does not deploy `spend-api`. Run its image in your own Deployment.
- [docs/tracing.md](docs/tracing.md) is a design for v0.6. No code uses it yet ([#188](https://github.com/mohanraj00/koodam/issues/188)).

## v0.4.0 (2026-11-20)

The API is `v1alpha1` and can change between tags. The App parts are off by default. [Known limits of v0.4.0](#known-limits-of-v040) lists the open limits.

### Agents

- Add `koodam usage --by cost-group` to show the Agent gateway usage for each saved cost group in a namespace, with a total and notes for Agents with no valid usage ([#337](https://github.com/mohanraj00/koodam/pull/337)).
- Add `spec.costGroups` to the Profile and the Agent label `koodam.dev/cost-group`. The controller checks the value before it makes a key, then saves it in `status.costGroup` and the gateway key metadata. A later label change does not change the group ([#335](https://github.com/mohanraj00/koodam/pull/335)).
- Add `status.runID` to the Agent. It is the UID of the Agent, so it does not change after a controller restart. The agent container has it in `KOODAM_RUN_ID` ([#315](https://github.com/mohanraj00/koodam/pull/315)).
- Add `spec.output.path` to the Agent. When the run ends, `status.output` has the SHA-256 digest and the size of this file. A sidecar container of the run pod computes the digest, and the controller never reads the file. [docs/agent-output.md](docs/agent-output.md) has the guide for durable output ([#315](https://github.com/mohanraj00/koodam/pull/315)).

### Apps (not active yet)

- Use the App label `koodam.dev/cost-group` for each new AppVersion key. Check it against the bound Profile, save it in `status.costGroup` and add it to the gateway key metadata ([#338](https://github.com/mohanraj00/koodam/pull/338)).
- Add the namespaced `App` and `AppVersion` types with their CRD rules. The CRDs are in `config/apps/crd/bases`, so the default install and the chart do not install them. ([#294](https://github.com/mohanraj00/koodam/pull/294)).
- Add the AppVersion controller. It makes a Deployment and a Service for each `AppVersion`, with one gateway key that has the daily budget, a scoped Role and traced egress. The pod reads the key from the read-only file `/etc/koodam/gateway/key`. A delete or `lifecycle: Retiring` blocks the key before the controller deletes an object. The controller is off by default. To use it, apply `config/apps/crd` and `config/apps/rbac`, and start the manager with `--apps-enabled`. The endpoints, the traffic weights and the admission check are not in this change. The condition `TracedEgress` of an AppVersion is `False` with the reason `NoEgressPolicy`, because no NetworkPolicy selects the App pods before #183. One block response of the gateway is the fence of a revoke. A gateway with more than one replica or worker keeps the auth cache window after the block, as for an Agent and a Workspace (#192) ([#307](https://github.com/mohanraj00/koodam/pull/307)).
- Add the endpoints of an `App` (`spec.endpoints`) and the App controller. Each endpoint names a Gateway API `Gateway`, a port name and a weight for each `AppVersion`. The controller makes one `HTTPRoute` with the name `kd-<app>.<endpoint>`, and the backend weights send the traffic to the Service of each version. Koodam has no router: the Gateway API implementation of the cluster moves the traffic. A version that is retiring, is not bound to the App or has no Service gets the weight 0. `status.endpoints` has the weights in effect and the route state. The controller starts on a cluster with no Gateway API, and then the route state is `NoGatewayAPI`. Session affinity, the drain of a retiring version and the kind test are not in this change ([#308](https://github.com/mohanraj00/koodam/pull/308)).
- Add a default-deny NetworkPolicy for the pods of each `AppVersion`. The policy permits no ingress by default. With `--app-ingress-namespaces`, the pods of these namespaces can send traffic to the ports of the app container. Use the namespace of the Gateway data plane. The egress is the pods of the egress proxy only. The manager makes the policy if it has `--egress-proxy-ip`, `--egress-proxy-namespace` and `--egress-proxy-pod-labels`, and then the condition `TracedEgress` is `True`. An App pod has no direct path to the API server with this policy ([#308](https://github.com/mohanraj00/koodam/pull/308)).
- Keep a client session on one version with the header `Koodam-App-Version`. The route of an endpoint has one rule for each version with a match on this header. A request with the header and the name of a version goes to that version only, if the version has a weight of more than 0 in the spec. A retiring version with such a weight keeps its rule for the drain time. A version with the weight 0 is not open to a caller, also while it retires. The app container has the name of its version in `KOODAM_APP_VERSION`. Gateway API session persistence is not in the standard channel of Gateway API v1.4.0, so Koodam does not use it. An endpoint has 15 versions at most ([#310](https://github.com/mohanraj00/koodam/pull/310)).
- Drain a retiring version before the revoke. With `lifecycle: Retiring`, the version gets no new session, and it keeps its key and its pods for `spec.drainSeconds` of the App (default 300). A session with the version header stays on the version in this time. Then the controller blocks the key and deletes the objects. Koodam cannot see a session, so the end of the drain time is the end of the sessions. A delete of the AppVersion does not wait. The conditions `TrafficAllowed` and `SessionsEnded` show the state ([#310](https://github.com/mohanraj00/koodam/pull/310)).
- Add `apps.enabled` to the chart. If it is true, the chart installs the App CRDs and the App role, and the manager runs the App controllers. With the egress proxy, the manager gets the selector of the proxy pods, and the policy of the proxy permits the App pods. The default is false. [docs/apps.md](docs/apps.md) has the use ([#311](https://github.com/mohanraj00/koodam/pull/311)).
- Add a kind test for the thin App. One App serves 2 versions with a split through Envoy Gateway, a header keeps a session on one version, and a retiring version drains before the revoke ([#311](https://github.com/mohanraj00/koodam/pull/311)).
- Add a `ValidatingAdmissionPolicy` for the AppVersion, in `config/apps/admission` and in the chart with `apps.enabled`. It refuses a change of `spec.template` after the version has a gateway key. It also refuses a name that is not a DNS label with 60 characters or fewer, and a port of the `app` container with no name, a protocol that is not TCP or a host port ([#312](https://github.com/mohanraj00/koodam/pull/312)).
- An `AppVersion` accepts `template.models`, a list of gateway models. The controller makes one key that permits each model of the list. `template.model` stays as the short form of a list with 1 item. The `app` container gets the list in `KOODAM_GATEWAY_MODELS` ([#313](https://github.com/mohanraj00/koodam/pull/313)).
- `template.model` and `budgetPerDay` are optional in an `AppVersion`. A version with no model gets no gateway key, no key Secret and no key alias in the status. It still gets its Role, its Service and its traced egress ([#313](https://github.com/mohanraj00/koodam/pull/313)).
- An `Agent` accepts `spec.models`, a list of gateway models. The controller makes one key that permits each model of the list, and the first model is the model of the harness. `spec.model` stays as the short form of a list with 1 item. An Agent has one of the two forms ([#314](https://github.com/mohanraj00/koodam/pull/314)).
- A `Workspace` accepts `gateway.models`, a list of gateway models. The controller makes one key that permits each model of the list, and the first model is the model of the harnesses. `gateway.model` stays as the short form of a list with 1 item. If the list changes, the controller blocks the key and makes a new key ([#326](https://github.com/mohanraj00/koodam/pull/326)).
- A `TestKey` accepts `spec.models`, a list of gateway models. Each model must be in the gateway of the Workspace. With no list, the key permits only the first model of the Workspace. The slot has a new file `models`, a JSON list of the permitted models ([#327](https://github.com/mohanraj00/koodam/pull/327)).
- The `status.usage` of a `TestKey` and of an `Agent` has a new list `models`. It has the spend, the calls and the tokens for each model of the key that has a call ([#328](https://github.com/mohanraj00/koodam/pull/328)).
- `make manifests` writes the App grants to `config/apps/rbac/role.yaml`. The default role and the chart get no App grant ([#294](https://github.com/mohanraj00/koodam/pull/294)).
- Add the signed claim check at the ingress of each App. With `apps.claimCheck.issuer` in the chart, each AppVersion pod gets the container `koodam-claim` in front of the `app` container. It accepts a JWT of the issuer with RS256 or ES256, and it checks `iss`, `aud`, `exp` and `nbf` with the keys of `apps.claimCheck.jwks`. A request with no valid claim gets the status 401. The `app` container gets the caller label and the tenant label in the headers `Koodam-Caller` and `Koodam-Tenant`, and it does not get the token. The claim check needs `egressProxy.enabled`, because only the NetworkPolicy of a version blocks a call with no claim. The condition `ClaimCheck` of the AppVersion is `True` only if the NetworkPolicy of the version exists and the controller applied the objects of the version ([#316](https://github.com/mohanraj00/koodam/pull/316), [#317](https://github.com/mohanraj00/koodam/pull/317), [#318](https://github.com/mohanraj00/koodam/pull/318), [#319](https://github.com/mohanraj00/koodam/pull/319)).
- The admission policy of the AppVersion refuses `template.rules` on a create and on a template change. The NetworkPolicy of an App pod has no path to the API server, so a version Role has no effect. [#340](https://github.com/mohanraj00/koodam/issues/340) adds this path ([#341](https://github.com/mohanraj00/koodam/pull/341)).

### Nookku preset

- If a harness selects `nookku`, the controller adds the init container `koodam-nookku-python` to the Agent Job pod and to the Workspace pod. It uses the image and the user of the harness container, and it fails with a fixed message if `python3` is absent or older than 3.10. An Agent run fails, and a Workspace pod stays in its init step. [docs/nookku-preset.md](docs/nookku-preset.md) has the requirement ([#366](https://github.com/mohanraj00/koodam/pull/366)).
- Add the Nookku data image definition in `images/nookku`. It has the pinned Nookku 0.5.9 wheel content and plugin files, with a SHA-256 check of each, and a launcher. It has no shell and no Python ([#368](https://github.com/mohanraj00/koodam/pull/368)).
- Add the flag `--nookku-image`. The reference needs a digest. If a harness selects `nookku`, an init container copies the pinned Nookku files from this image into the pod, and `nookku` is on the `PATH` of the harness. With no flag, an Agent with `nookku` fails, and a Workspace has `Harnesses=False` with the reason `NoNookkuImage`. An Agent with Claude Code and `nookku` gets `CLAUDE_CODE_DISABLE_TERMINAL_TITLE=1` ([#369](https://github.com/mohanraj00/koodam/pull/369)).

### Evidence gate (Apps, not active yet)

- Add `spec.gate` and `status.evidence` to the AppVersion, and the condition `Evidence` ([#348](https://github.com/mohanraj00/koodam/pull/348)).
- Add the report parser and the fixed programs that the gate Job runs ([#350](https://github.com/mohanraj00/koodam/pull/350)).
- Add the spec of the gate Job. The pod has no ServiceAccount token, no gateway key and no Secret. A NetworkPolicy permits only the pods of the version and the cluster DNS ([#351](https://github.com/mohanraj00/koodam/pull/351)).
- Run the gate Job of an AppVersion and check its report. The controller makes `status.evidence`, and a user cannot write it ([#352](https://github.com/mohanraj00/koodam/pull/352)).
- Hold a gated AppVersion at the traffic weight 0 until the verdict of its gate is `pass` ([#353](https://github.com/mohanraj00/koodam/pull/353)).
- Add the seam test with the pinned Nookku release 0.5.9. It checks the wheel by its SHA-256 and makes a sealed gate folder from the conformance cases ([#357](https://github.com/mohanraj00/koodam/pull/357)).
- Add the kind test of the evidence gate. One gate passes and one gate fails, and the test checks the condition, the record and the route weights ([#363](https://github.com/mohanraj00/koodam/pull/363)).
- Add the design and the use of the gate in [docs/evidence-gate.md](docs/evidence-gate.md) and [docs/apps.md](docs/apps.md) ([#334](https://github.com/mohanraj00/koodam/pull/334), [#355](https://github.com/mohanraj00/koodam/pull/355)).
- Add the offline verifier of a signed approval record (`entelos.record/1`): a strict JSON parser, the check of a signed record against a key set that the caller gives, and the decision check. The decision must have the kind `human`. The verifier refuses a different scope, function or subject, and a time outside the validity dates. No controller calls this verifier yet, so no resource uses an approval record ([#360](https://github.com/mohanraj00/koodam/pull/360), [#361](https://github.com/mohanraj00/koodam/pull/361), [#362](https://github.com/mohanraj00/koodam/pull/362)).

### Security and checks

- Drop all capabilities of the user containers of an App pod ([#333](https://github.com/mohanraj00/koodam/pull/333)).
- Check the generated files in CI ([#330](https://github.com/mohanraj00/koodam/pull/330)).
- Repin the shared gates ([#358](https://github.com/mohanraj00/koodam/pull/358)).

### Release

- Record the v0.4.0-alpha.1 tag in the docs ([#306](https://github.com/mohanraj00/koodam/pull/306)).
- Each release has 2 sample files as assets: `egress-spans.jsonl` and `gateway-log.jsonl`. A kind run of the tagged commit makes them, and `checksums.txt` has the SHA-256 of each file. The e2e test refuses a sample with the master key, a word with the key prefix `sk-` or a bearer token. [docs/egress-spans.md](docs/egress-spans.md) names the files and says how to download them ([#336](https://github.com/mohanraj00/koodam/pull/336)).
- Each release has a third sample file, `app-ingress-spans.jsonl`, from the thin App test on kind, with its SHA-256 in `checksums.txt`. Each App ingress span has the contract version `v`. [docs/app-ingress-spans.md](docs/app-ingress-spans.md) is the contract. The sample check also refuses a signed token (JWT) ([#347](https://github.com/mohanraj00/koodam/pull/347)).

### Known limits of v0.4.0

- The AppVersion controller has no watch on NetworkPolicy. If a user deletes or changes the policy of a version or of a gate pod, the controller restores it at the next reconcile ([#359](https://github.com/mohanraj00/koodam/issues/359)).
- A valid signed approval record does not show that it is the current selection. A later reject, a suspension or a new snapshot can replace it, and only the Host answers that ([#364](https://github.com/mohanraj00/koodam/issues/364)).
- With the signed claim check on, the gate pod has no claim, so each gate message gets a refusal and the gate gives `Evidence=False/Failed` ([#354](https://github.com/mohanraj00/koodam/issues/354)).
- The plugin preset for Nookku in the harness pod has the Python check and the copy of the pinned Nookku 0.5.9 files from a data image that you give with `--nookku-image`. No published data image exists yet. The proofs with a real harness are not done ([#83](https://github.com/mohanraj00/koodam/issues/83)).

## v0.4.0-alpha.1 (pre-release, 2026-11-12)

This is a pre-release, not the v0.4 release. The API is `v1alpha1` and can change between tags. Some parts are in the tag but are not active yet. The sections below mark those parts.

### TestKeys and Nookku tests

- Add the namespaced `TestKey` API and the optional test-key limits of a Workspace ([#208](https://github.com/mohanraj00/koodam/pull/208)).
- Issue a gateway key for each TestKey, and revoke it at the end of its TTL or on a delete ([#280](https://github.com/mohanraj00/koodam/pull/280)).
- Mount the TestKey slot in the Workspace pod at `/etc/koodam/test-gateway`. A Workspace delete waits for the TestKey revokes ([#281](https://github.com/mohanraj00/koodam/pull/281)).
- Add the optional `nookku` plugin set to the harness API, with the PVC check for an Agent ([#214](https://github.com/mohanraj00/koodam/pull/214)).
- Give the Nookku test folder to Agent and Workspace pods, and export `NOOKKU_TESTS_DIR` in a login shell ([#282](https://github.com/mohanraj00/koodam/pull/282)).
- Add a kind test. One Nookku test gets its own TestKey, calls the gateway with it, and the key is revoked after the TTL ([#288](https://github.com/mohanraj00/koodam/pull/288)).
- Not active yet: the Nookku install, the plugin pin and the runtime dependencies. These steps wait for owner approval.

### Apps (not active yet)

- Add App pod identity to egress spans ([#206](https://github.com/mohanraj00/koodam/pull/206)).
- Add App targets to `koodam trace` ([#207](https://github.com/mohanraj00/koodam/pull/207)).
- Add envtest tests for the App template rule and the finalizer enrollment fence ([#205](https://github.com/mohanraj00/koodam/pull/205)).
- Add the CRD routing plan for the App output ([#226](https://github.com/mohanraj00/koodam/pull/226)).
- Not active yet: the `App` resource, the traffic split and the rollout.

### Agent ingress (not active yet)

- Add the optional, immutable `Agent.spec.ingressPort`. The default chart and Kustomize output refuse the field ([#210](https://github.com/mohanraj00/koodam/pull/210), [#212](https://github.com/mohanraj00/koodam/pull/212)).
- Add the strict Agent admission checks, the HTTP handler and the admission binary ([#213](https://github.com/mohanraj00/koodam/pull/213), [#215](https://github.com/mohanraj00/koodam/pull/215), [#216](https://github.com/mohanraj00/koodam/pull/216)).
- Add the source for the Agent admission guard and workload ([#221](https://github.com/mohanraj00/koodam/pull/221), [#222](https://github.com/mohanraj00/koodam/pull/222)).
- Add the ingress port to the Agent run Job ([#220](https://github.com/mohanraj00/koodam/pull/220)).
- Read the Agent run state from the API server, not from the cache ([#217](https://github.com/mohanraj00/koodam/pull/217)).
- Check the ingress caller with TokenReview and SubjectAccessReview, and keep the caller identity for the span ([#233](https://github.com/mohanraj00/koodam/pull/233), [#234](https://github.com/mohanraj00/koodam/pull/234), [#235](https://github.com/mohanraj00/koodam/pull/235), [#236](https://github.com/mohanraj00/koodam/pull/236)).
- Parse the ingress route. Resolve and check the ingress target pod and its NetworkPolicy ([#237](https://github.com/mohanraj00/koodam/pull/237), [#238](https://github.com/mohanraj00/koodam/pull/238), [#239](https://github.com/mohanraj00/koodam/pull/239), [#240](https://github.com/mohanraj00/koodam/pull/240), [#242](https://github.com/mohanraj00/koodam/pull/242), [#244](https://github.com/mohanraj00/koodam/pull/244), [#253](https://github.com/mohanraj00/koodam/pull/253), [#254](https://github.com/mohanraj00/koodam/pull/254)).
- Add the ingress span record, its mapping, its JSON encoding and a bounded writer ([#223](https://github.com/mohanraj00/koodam/pull/223), [#225](https://github.com/mohanraj00/koodam/pull/225), [#228](https://github.com/mohanraj00/koodam/pull/228), [#230](https://github.com/mohanraj00/koodam/pull/230), [#231](https://github.com/mohanraj00/koodam/pull/231)).
- Not active yet: the manager flag `--agent-ingress-enabled` is off by default ([#219](https://github.com/mohanraj00/koodam/pull/219)). No ingress handler, Deployment or Service uses this code yet.

### RBAC generation

- Put the RBAC markers of the base role and the App role in separate packages, and generate each role separately ([#227](https://github.com/mohanraj00/koodam/pull/227), [#229](https://github.com/mohanraj00/koodam/pull/229), [#241](https://github.com/mohanraj00/koodam/pull/241), [#245](https://github.com/mohanraj00/koodam/pull/245)).
- Validate the generated role output ([#232](https://github.com/mohanraj00/koodam/pull/232)).

### Chart

- Add a PodDisruptionBudget and a node spread for the egress proxy ([#204](https://github.com/mohanraj00/koodam/pull/204)).

### Build and CI

- Retry the harness downloads after a gateway error, and retry the envtest download ([#277](https://github.com/mohanraj00/koodam/pull/277), [#278](https://github.com/mohanraj00/koodam/pull/278)).
- Update the Go toolchain to go1.26.11 ([#284](https://github.com/mohanraj00/koodam/pull/284)).

### Governance

- Adopt the project standard and its shared gates ([#256](https://github.com/mohanraj00/koodam/pull/256), [#259](https://github.com/mohanraj00/koodam/pull/259), [#260](https://github.com/mohanraj00/koodam/pull/260), [#268](https://github.com/mohanraj00/koodam/pull/268), [#269](https://github.com/mohanraj00/koodam/pull/269), [#286](https://github.com/mohanraj00/koodam/pull/286)).
- Add `CONSTITUTION.md`, and point `CONTRIBUTING.md` to it ([#274](https://github.com/mohanraj00/koodam/pull/274), [#275](https://github.com/mohanraj00/koodam/pull/275)).
