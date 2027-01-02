# Threat model

Release: v0.8.0.

This document gives the threats that Koodam controls. For each threat, it gives the control, the test that proves the control, and the risk that stays. [SECURITY.md](../SECURITY.md) tells you how to report a problem.

| Item | Value |
| --- | --- |
| Owner | The maintainer |
| Last review | 2026-12-13, for v0.8.0 |
| Next review | Before each release tag, as step 8 of the [release checklist](release-checklist.md) |

A test name in this document is a Go test function, or a Ginkgo `It` text in quotes. A test row that names an open PR gives a control that is not on `main` yet. When that PR merges, the next review changes the row to the test file on `main`.

## Assets and trust boundaries

The assets are:

- the gateway master key, which the controller holds;
- the gateway key of each Agent run, Workspace, TestKey and AppVersion;
- the login files, the SSH host key and the home PVC of a Workspace;
- the spend data of the runs;
- the identity of the caller of an App;
- the signing key of the model file manifest, and the model files.

The trust boundaries are:

1. **The cluster operator and the controller.** The operator installs the chart and owns the `koodam-system` namespace. The controller and the operator are trusted.
2. **A namespace user.** A user who can make an Agent or a Workspace in a namespace is trusted in that namespace only. The user is not trusted with the master key or with a different namespace.
3. **The code in a pod.** The code in an Agent run pod, a Workspace pod or an App pod is not trusted. It can be a harness that follows a bad prompt.
4. **The gateway and the internet.** LiteLLM is a dependency that the controller trusts with the master key. The internet is not trusted.

### The pods that Koodam makes

This table gives each pod type with the egress proxy on. "Guard" is [the start guard](traced-egress.md#the-start-guard).

| Pod | Who selects the code | NetworkPolicy | Guard |
| --- | --- | --- | --- |
| Agent run | A namespace user | Yes, in the namespaces of `workspace.networkPolicy.namespaces` | Yes, in the same namespaces |
| Workspace | A namespace user | Yes, in the same namespaces | Yes, in the same namespaces |
| App version | A namespace user | Yes | Yes |
| Evidence gate | A namespace user: the image is in `spec.gate` of the AppVersion | Yes | Yes |
| Claim check | Koodam: the image of the chart and a fixed command | Yes | No |
| Controller, model file server | The operator | No | No |
| Conversion | The operator | Yes, if `conversion.networkPolicy.enabled` is `true` | No |
| Egress proxy | The operator | Yes, if `egressProxy.networkPolicy.enabled` is `true` | No |
| LiteLLM, PostgreSQL of the bundled gateway | The operator | Yes | No |

## T1. The master key leaks

The master key can make, renew and block each key, and read each spend. A leak gives full control of the gateway.

- **Control.** The controller reads the master key from a file (`--gateway-master-key-file`). The chart mounts the file from the Secret of `gateway.masterKeySecret` into the controller pod. In the bundled mode, the LiteLLM pod also reads it. An Agent, Workspace or App pod gets its own key, and never the master key. The gateway client removes the key values and the master key from each error. It sends each key in a body or a header, not in a URL, and it does not follow a redirect.
- **Test.** `internal/gateway`: `TestErrorsDoNotContainTheMasterKey`, `TestErrorsDoNotContainTheKey`, `TestKeyIsNotInURLs` and `TestRedirectsAreNotFollowed`.
- **Residual risk.**
  - A person who can read Secrets in `koodam-system`, or exec into the controller pod, gets the master key. Give that access to the operator only.
  - No test checks that the chart gives the master key only to the controller pod and the bundled LiteLLM pod. The chart templates are the record.
  - LiteLLM stores the master key and the keys. A problem in LiteLLM is outside this model.

## T2. A key stays valid after its use ends

A key that stays valid after the run lets a copy of the key spend more.

- **Control.** Each key permits only the models of its object, with a budget and a TTL. When the Job ends, or when the user deletes the object, the controller blocks the key first. Then it deletes the access and reads the spend. A finalizer holds the object until the gateway confirms the block. The controller blocks a key by the hash in the status when the Secret is gone.
- **Test.** `internal/controller/agent_controller_test.go`: "revokes when the Job ends", "revokes when the Agent is deleted during a run", "revokes after a controller restart during a run" and "revokes by the status hash when the Secret is gone". `internal/controller/workspace_controller_test.go`: "blocks the key before it stops the pod when the binding goes, and runs again when it returns". `internal/controller/appversion_controller_test.go`: "keeps the Secret, the objects and the finalizer while the gateway does not confirm the block". `internal/gateway`: `TestCreateKeySendsBudgetModelAndTTL`.
- **Residual risk.** The key is valid until the block completes. A copy of the key can spend up to the budget in that time.

## T3. A credential goes into a log, an event or the status

- **Control.** The controller writes the key alias and the SHA-256 hash of the key, and no key value. The SSH host key and the login files stay in Secrets.
- **Test.** `internal/controller/workspace_controller_test.go`: "writes no private key text to the status, the events or the log". `internal/controller/appversion_controller_test.go`: "makes the key, the Role, the Deployment and the Service, and writes only the alias and the hash".
- **Residual risk.** A harness in a pod can print its own key to its own log. Koodam does not control the output of the code in a pod.

## T4. The code in a Workspace pod gets more access than the pod

A Workspace pod runs code that the user and the harnesses start. The pod is the trust boundary of that code.

- **Control.** The pod meets the Pod Security `restricted` profile. It runs as uid 1000 with no privilege escalation, all capabilities dropped, the `RuntimeDefault` seccomp profile and no hostPath volume. It has no ServiceAccount token, so it has no Kubernetes API access. It has no Service and no public port. sshd listens on TCP port 2222 and accepts only the public keys of `spec.sshPublicKeys`. The chart applies the Workspace NetworkPolicy in each namespace in `workspace.networkPolicy.namespaces`. The policy blocks direct connections from other pods by default. If `workspace.networkPolicy.sshFrom` lists peers, the policy permits only those peers on TCP port 2222. `koodam tunnel` uses the developer's `pods/portforward` permission. The kubelet connects in the pod network namespace.
- **Test.** `internal/controller/workspace_controller_test.go` checks the Pod Security `restricted` profile. The chart tests `TestWorkspaceNetworkPolicy` and `TestWorkspaceNetworkPolicySSHFrom` check ingress with an empty list and with one peer. `test/e2e/networkpolicy_test.go` checks egress. It checks that a pod in another namespace cannot connect to TCP port 2222. It checks that a port-forward reaches the same port.
- **Residual risk.**
  - The pod holds the gateway key, the login Secret and the home PVC. Code in the pod can read them. Treat each harness in a Workspace as able to use them.
  - A person who has `pods/exec` or `pods/portforward` in the namespace can reach the pod.
  - The policy needs a CNI that enforces NetworkPolicy. Other NetworkPolicies can permit more sources.
  - A namespace that is not in `workspace.networkPolicy.namespaces` gets no policy. There, a caller that can reach the pod IP can connect to port 2222 directly, and the SSH key is the only control. Remove the key from `spec.sshPublicKeys` to stop this caller.
  - The pod shares the node kernel. Set `runtimeClassName: gvisor` in `spec.podTemplate` for a stronger boundary. See [workspaces.md](workspaces.md).

## T5. A pod template reads a Secret of Koodam

The controller makes the pod, so the pod can read a Secret that the user cannot read.

- **Control.** The shared pod template check refuses, for Agent, Workspace and AppVersion: a Secret with the prefix `kd-` or `kt-`; the Secret names `koodam-login`, `*-gateway` and `*-ssh-host`, also if the Secret does not exist; a Secret that a Koodam object owns; and a `serviceAccountToken` source in a projected volume. It also refuses a claim name of the form `home-*-0`, also if the claim does not exist, and a PersistentVolumeClaim that a Koodam object owns or labels, for example the home claim of a different Workspace. It refuses the template before it makes a key. Each Workspace pod uses its own ServiceAccount `workspace-<name>`, with no grant and with automount off.
- **Test.** `internal/controller/podtemplate_test.go`: `TestWorkloadTemplateRefusals` (each reserved name and a token projection, for each kind) and `TestWorkspaceServiceAccount`. `internal/controller/workspace_controller_test.go`: "refuses a reference to a Secret that Koodam owns, and accepts a user Secret". `TestOwnedClaims` and `TestWithPodTemplateRefusesHomeClaim`. `internal/podtemplate`: `TestMergeRefuses` and `TestValidateRefusesHomeClaims`.
- **Residual risk.** A reference to a different Secret that does not exist is permitted, because the user can make it later. [workspaces.md](workspaces.md) gives this limit.

## T6. A run gets more Kubernetes access than the operator permits

- **Control.** The `agent-ceiling` ClusterRole is the most that the Role of a run or a version can grant. The controller refuses a rule outside it before it makes a key.
- **Test.** `internal/controller/agent_controller_test.go`: "fails a rule outside the ceiling before it makes a key". `internal/controller/appversion_controller_test.go`: "makes no key for a rule that is not in the ceiling".
- **Residual risk.** The operator sets the ceiling. A wide ceiling gives each run that access.

## T7. A pod sends data out with no trace

With traced egress, the egress proxy records each call of a pod. A pod that goes around the proxy has no record.

- **Control.** A NetworkPolicy makes the pod egress default-deny, except to the proxy, the API server and `extraEgress`. The pod DNS is the proxy. The proxy refuses a source pod that it does not know, and it closes that connection. One pod, and all the pods of one namespace together, can hold only a part of the connections of the proxy, and a tunnel has a maximum life. It refuses a connection to a private, loopback, link-local or metadata address. It refuses a CONNECT host that is not equal to the TLS SNI, and a call with no TLS on the TLS port. A header from an App pod cannot change the pod identity. The span of a model call does not have the key. The first init container of the pod lets the other containers start only after the egress part of the policy is active ([The start guard](traced-egress.md#the-start-guard)).
- **Test.** `test/e2e/egress_test.go`: "blocks each call that does not go through the proxy" and "traces the planted calls of an Agent and a Workspace with the pod identity". `internal/egress`: `TestProxyRefusesUnknownSource`, `TestIsPublic`, `TestConnectRefusesFront`, `TestConnectRefusesNoTLS`, `TestAppHeadersCannotChangeIdentity`, `TestLLMRouteKeepsTheKeyOutOfTheSpan`, `TestNamespaceLimit`, `TestRefusalDoesNotWaitForTheSink`, `TestRefusalClosesTheConnection` and `TestMaxLife`. `internal/controller/appversion_controller_test.go`: "makes a default-deny NetworkPolicy with egress to the proxy only, and then the egress is traced". `internal/startguard`: `TestWaitEndsAfterThePolicyIsActive` and `TestWaitWithNoActivePolicy`. `cmd/egress-proxy`: `TestProbesAreNotAProxy` and `TestPolicyTestPortsCloseEachConnection`. `internal/controller/appversion_gate_job_test.go`: "puts the start guard first in the gate pod, and opens only the test port of the proxy for it". `internal/controller/start_guard_test.go`: `TestStartGuardIsBeforeEachOtherContainer` and `TestStartGuardNeedsThePolicy`. `test/chart/egressproxy_test.go`: `TestStartGuard`.
- **Residual risk.** The limits in [traced-egress.md](traced-egress.md) apply:
  - The start guard tests the egress of the pod, not the ingress, and its quiet time is not a guarantee for each network plugin. A network plugin can permit traffic that the policy forbids when the plugin is overloaded or stalls, also long after the start of a pod. Thus the policy is only as strong as the plugin. With `egressProxy.startGuard.enabled=false`, a container starts with no wait for the policy ([The limits of the guard](traced-egress.md#the-start-guard)).
  - The proxy does not decrypt TLS. It does not stop a tunnel or DNS over HTTPS inside an allowed call.
  - A managed cluster can have more paths out, for example the cloud metadata service. The e2e test checks kind only.
  - A call to the API server or to an `extraEgress` peer has no span.
  - Several namespaces together can use all the connections of a proxy listener ([The connection limits](traced-egress.md#the-connection-limits)).
  - With `apps.apiServerEgress` set, an App pod with `template.rules` can reach the API server directly. The API server uses the pod's ServiceAccount permissions to check its calls.

## T8. A caller of an App forges an identity

- **Control.** With the claim check, each request to an App goes through the check pods of the version. They are in the check namespace, to which a user of an App namespace has no access. The check accepts RS256 and ES256 only, and checks the signature, `iss`, `aud`, `exp` and `nbf`. A request with no valid claim gets 401. The check sets `Koodam-Caller` and `Koodam-Tenant`, and removes the values that the caller sends. It does the same for each header with the prefix `Koodam-Claim-`, also in a spelling with an underscore. It refuses a selected claim with a line break, a comma or a too large value. The JWKS must have public keys only. The NetworkPolicy of the version permits ingress only from the check pods of the version. If no check pod can serve, each request fails. Before the Service of the check exists, the route uses the Service of the App namespace only if the status of the version shows that the claim check protected it before. Thus, for a new version, a Service that a user makes in the App namespace gets no request from the route.
- **Test.** `internal/appclaim`: `TestVerifyRefuses`, `TestCheckHandler`, `TestParseKeySetRefuses`, `TestVerifyReadsTheSelectedClaims` and `TestCheckGivesTheSelectedClaims`. `internal/controller/appversion_check_test.go`: `TestClaimCheckPolicies`, `TestClaimCheckReplicas`, `TestClaimCheckNamespaceMaximum`, `TestClaimCheckFullUpdate` and `TestClaimCheckCutover`. `test/e2e/app_test.go`: "sends no request to the App while the claim check is down" and "gives the App the selected claims of the token".
- **Residual risk.** The kubelet sends the probes directly to the `app` container. The check protects a version only while its NetworkPolicy exists and the network plugin applies it. A plugin that permits traffic when it is overloaded or stalls also permits a request that does not go through the check. The app container starts after the egress part of this policy is active, but the guard does not test that the network plugin also applies the ingress part at that time ([The limits of the guard](traced-egress.md#the-start-guard)). The AppVersion controller does not watch the NetworkPolicies. If a user deletes or changes the policy of a version or of a gate pod, the controller restores it only at the next reconcile of the version. For a gate pod, that reconcile can be the end of the gate Job ([#359](https://github.com/mohanraj00/koodam/issues/359)). The `ClaimCheck` condition shows if the policy exists. A person with access to the check namespace can read the seeds of the tenant tokens. The connection from the check pod to the App pod has no TLS from Koodam, so a person who can read the pod network can read the permitted requests. A JWKS rotation needs a change of the chart value. The check pods of all the Apps are in one namespace. A version has a maximum of 10 check pods, and the versions of one namespace have a maximum of 100 together ([apps.md](apps.md#the-signed-claim-check)). The total of the cluster grows with the number of the App namespaces.

## T9. A viewer reads the spend of a different namespace

The spend API and the operations page show the runs and the spend.

- **Control.** Each request needs a bearer token. In the viewer mode, the server checks the token with a TokenReview. Then it does a SubjectAccessReview for `list` on `agents.core.koodam.dev` in each namespace, and returns only the permitted namespaces. No response has a key value or a key hash. The page keeps the token in memory only, and its Content-Security-Policy permits no inline script and no other origin.
- **Test.** Each row is a test on `main`:
  - `internal/spendapi/api_test.go`, `TestServeRunsAndSpend`. Each call of this test checks that no body has a key value, a key hash or the token.
  - `internal/spendapi/viewer_test.go`, `TestViewerSeesOnlyPermittedNamespaces` and `TestViewerRefusals`.
  - `internal/spendapi/run_test.go`, `TestViewerReadsOneRun` and `TestRunDetail`. The run path checks the namespace of the path only, and a container state has no termination message.
  - `internal/spendapi/redact_test.go`, `TestEachRedactionPattern`, has a test for each redaction pattern. `internal/spendapi/run_test.go`, `TestConditionMessagesAreRedacted`.
  - `internal/spendapi/log_test.go`, `TestLogHasNoCredential` and `TestLogLimitsAndReviews`. A log response has no key value, key hash, token or login value, and the log path needs `get` on `pods/log`.
  - `internal/spendapi/watch_test.go`, `TestWatchLatency` and `TestWatchRefusals`. The watch path checks the namespace of the path only, and it limits the open watches. `TestWatchCallerLimit` and `TestWatchAccessRecheck` show the limit for each caller and the check during a watch.
  - `internal/opspage/page_test.go`, `TestPolicyAndPageHaveNoInlineCode` and `TestPageKeepsTheTokenInMemory`.
  - `examples/operations-page/main_test.go`, `TestExample`.
  - `internal/spendapi/budgets_test.go`, `TestServeBudgets`. `/v1/budgets` uses the same namespace scope as the other paths.
- **Residual risk.** The static token mode and the claim mode show each configured namespace to each valid caller. Use the viewer mode for people. In the viewer mode, the server needs `create` on `tokenreviews` and `subjectaccessreviews`. Give this access to the ServiceAccount of the spend API only. The log path redacts only the credentials that a fixed pattern matches. A credential in another form, for example a password with no field name, stays in a log response. A viewer who can get `pods/log` can read the same log with `kubectl logs` and no redaction. A watch checks the token and the access again every 1 min, so a viewer can get status events for up to 1 min after its token ends or a change of RBAC removes its access. One caller can open 10 watches. A caller with more than one user name can open more.

## T10. A tenant or a zone goes past its limit

A tenant of an App can use more than its quota. A call or a pod can go out of its zone.

- **Control.** The claim check refuses a tenant over its rate limit or quota with a typed reason. The code in an App pod cannot select the tenant of a model call: the claim check signs a tenant token for the tenant of each request, and the egress proxy accepts a model call of an App pod only with a valid token. The proxy sets the gateway customer ID from the namespace of the identified App pod and the tenant label in the verified token. Each namespace has separate quotas and usage for the label. A model call of an Agent pod or a Workspace pod gets a reserved customer. The proxy refuses the gateway key of an AppVersion in a model call of a pod that is not a pod of that AppVersion. The claim check refuses a caller of a different zone. The gateway refuses a model route of a different zone. The egress proxy refuses a host of a different zone. The admission policy refuses a pod placement out of the zone. With the bundled gateway, a NetworkPolicy permits ingress to the gateway only from the controller, the spend API and the egress proxy, and a second one permits ingress to its database only from the gateway. Thus a pod cannot connect to the gateway around the proxy.
- **Test.** Each row is a test on `main`:
  - `internal/appclaim/tenant_test.go`, `TestCheckTenantRefusals`.
  - `internal/egress/tenant_test.go`, `TestTenantTokenBindsTheModelCall` and `TestTenantTokenRefusals`.
  - `internal/controller/appversion_token_test.go`, `TestTenantTokenKeyOfAVersion` and `TestTenantTokenKeyIsInTheStatusBeforeThePods`.
  - `internal/egress/tenantkeys_test.go`, `TestTenantKeysWatch`. `internal/egress/appkey_test.go`, `TestAppKeyOutOfPodIsRefused`. `test/e2e/app_test.go`: "counts a model call only on the tenant of the token".
  - `internal/appclaim/zone_test.go`, `TestCheckRefusesZone`.
  - `test/chart/zone_test.go`, `TestZoneRoutes`.
  - `internal/egress/zone_test.go`, `TestOutOfZoneRefused`.
  - `internal/controller/zone_policy_test.go`, "refuses a node selector for a different zone or region".
  - `test/chart/gateway_networkpolicy_test.go`, `TestGatewayNetworkPolicies`. `test/e2e/networkpolicy_test.go`: "lets a Workspace pod reach only DNS, the gateway and the public internet".
- **Residual risk.** The tenant label comes from the claim, so the issuer must be trusted. An app can use the tenant token of a request for a different model call until the token ends. A principal that can create pods or read Secrets in the namespace of an App can read the seed of the tenant token and sign a token for each tenant label. The proxy trusts the pod labels for the identity of a pod, so a principal that can change pod labels can change that identity. The policies of the bundled gateway need a network plugin that enforces NetworkPolicy. With no egress proxy, they admit each pod with a label of an Agent, a Workspace or an App, in each namespace, so a principal that can make pods can call the gateway with a key that it has. A peer in `gateway.bundled.networkPolicy.extraFrom` and each pod in the release namespace with the label of the controller, the proxy or the spend API can also connect. A principal that can make pods in the release namespace can give a pod the label of the gateway and connect to the database, but it still needs the password. `kubectl port-forward` and a process on the node of the gateway are not in the policies. A gateway of the mode `existing` at a public address, or an `extraEgress` rule that opens the gateway, lets a pod call the gateway around the proxy. The key check of the proxy is defense in depth, not a full bind of the gateway key to the pod: an App pod can send its key to a different pod, and that pod can use the key in a call around the proxy, or in a key location that a different gateway version reads. An app can also make the model call itself for a different pod, with a token of a tenant that sent a request in the life of the token. The claim check refuses a tenant at its quota from the gateway count of that tenant, so each of these paths can also fill the quota of a tenant that did not cause the calls. With `apps.claimCheck.tenantToken=false`, the code in an App pod selects the customer ID of each model call. A `TenantQuota` with no `appRef` gives a tenant its rate one time for each App of the namespace. Each pod of an App has its own token bucket with a burst of 1 or more, so a tenant can get one request from each pod at one time, which can be more than the burst of its `TenantQuota` ([#428](https://github.com/mohanraj00/koodam/issues/428)). The pods of an App do not read a new limits file at the same time. Thus, after a new version gets a weight or a version gets more replicas, a tenant can get more than its rate until each pod reads the new file ([#428](https://github.com/mohanraj00/koodam/issues/428)). The limit `requests` of a `TenantQuota` comes from a read of the gateway count at an interval. Thus a tenant can make more model calls than this limit until each pod has the quota mark, and only a rate limit or a spend limit of the same `TenantQuota` limits these calls ([#429](https://github.com/mohanraj00/koodam/issues/429)). The zone controls apply only to the namespaces of the install. The placement policy of a zone is a list of refused placements, not a full control of the node of a pod. The owner of an App can direct a pod to a node of a different zone with a field of the pod template that the policy does not examine, for example a pod affinity, a different node label, a toleration or a scheduler name. Thus a cluster with nodes of 2 zones also needs a control of the cluster, for example a node selector for each namespace ([#433](https://github.com/mohanraj00/koodam/issues/433)). [tenants.md](tenants.md) gives the typed reasons.

## T11. A namespace user raises the period budget of the namespace

A user of a namespace can try to change the `SpendBudget` of the namespace, so that more runs start in the period.

- **Control.** The chart gives no write role for `spendbudgets`, except the role of the manager. The viewer role has only `get`, `list` and `watch`, and no role of the chart has an aggregate label, so the Kubernetes roles `edit` and `admin` get no rule. The API accepts only the name `default`, so a user cannot add a second budget for the namespace. The controller sets the egress byte cap of a run and the action at the cap in the pod env, and removes each value of these names from the Agent spec. With `egressBytesPerRun`, the ledger reserves the cap of each run before the run starts, so concurrent runs cannot together get more than the limit. For such a run, each proxy pod applies the cap divided by the count of the proxy replicas, so the proxy pods together do not permit more than the cap. With no `egressBytesPerRun`, each proxy pod applies the full cap. The proxy counts the bytes during the copy. With `egressAtCap: Close`, the proxy also closes the open connections of a run at its cap. The proxy serves the egress totals of a run only to a token of the controller ServiceAccount for the proxy audience. The NetworkPolicy of the proxy permits only the controller pods to the totals port.
- **Test.** `test/chart/spendbudget_test.go`, `TestSpendBudgetRolesOnlyRead`. `internal/controller/spendbudget_crd_test.go`: "refuses an object that is not valid". `internal/controller/spendbudget_ledger_test.go`: "holds a run until the next period when the period limit has no room", "releases the reservation of a deleted run", "adds the egress bytes of a run to the period at the revoke, and caps the next run", "waits for a proxy pod that is not ready, and after the wait settles the ready totals with an event", "removes a cap value from the Agent spec, and gives no cap without the egress proxy", "reserves the egress bytes of each run, and holds a run that does not fit", "keeps concurrent runs in the period limit, plus the bound of the proxy" and "keeps the egress reservations in a rebuild of the ledger". `internal/egress/meter_test.go`: `TestConnectEgressBytesCap`, `TestConnectClosesAtTheCap`, `TestTransparentTLSClosesAtTheCap`, `TestHTTPClosesAtTheCap`, `TestHTTPUpgradeCountsAndClosesAtTheCap`, `TestRunMeterReplicas`, `TestRunMeterStopsAtTheCap`, `TestRunMeterKeepsActiveRun`, `TestTotalsHandler` and `TestTokenReviewer`. `test/chart/egressproxy_test.go`: `TestEgressProxyTotals`.
- **Residual risk.** A cluster admin can bind a write role to a namespace user. A role with a wildcard resource, outside the chart, also gives write access. A user who can delete Agents can delete a waiting run, but not the reservation of an active run: the finalizer moves the reservation to the spend. The ledger counts only Agent runs. The egress byte limit is a hard limit only with `egressBytesPerRun` and `egressAtCap: Close`. Then the bytes of a period can go above the limit only by the copy steps in progress, 32 KiB for each direction of each open connection. With the defaults, concurrent runs do not reserve bytes, each proxy pod applies the full cap to its own count, and an open connection continues at the cap. In the 2 cases, a restart or a rollout of the proxy sets its counts to 0, and the header bytes of a plain HTTP call do not count. A scale of the proxy Deployment without the chart gives each proxy pod an incorrect part of the cap of a run with a reservation. If a proxy pod is not ready 5 minutes after the end of a run, the ledger does not count that pod, and the Agent gets a Warning event `EgressTotalsPartial` ([spend-budgets.md](spend-budgets.md#egress-bytes)).

## T12. Untrusted content gives instructions to the model

A document, a web page or a tool reply that an agent reads can hold instructions for the model. A harness that follows them can try to send data out or to change the work of the run.

- **Control.** The egress policy is the boundary (T7): a pod that follows an instruction still cannot call a host that its policy refuses, and each call that goes out has a span. The optional [gateway guard](gateway-guard.md) is one more layer. It examines the tool replies and the documents in each model request with fixed rules, and it records, marks or blocks a match. Each decision gives a gateway log line with the policy version and a digest of the content, and no content.
- **Test.** `tests/test_guard_hook.py` (a planted injection and a clean reply in each request form, for each action), `test/chart/guard_test.go`, and the kind test in `test/e2e/egress_test.go`: the guard records a planted tool reply, and the egress proxy refuses the host that it names. `make guard-image-check` proves each action in the pinned gateway image, and that a request cannot turn off the hook.
- **Residual risk.** The guard is a tripwire for known forms, not a defense. [gateway-guard.md](gateway-guard.md) lists what it cannot detect, for example a paraphrase, encoded text or an instruction across blocks. The guard is off by default. It covers only the bundled gateway and the model calls with a gateway key. A model call with a subscription login goes in a TLS tunnel that no part of Koodam can read. With the action `block`, a hostile page or a false match stops the run, because the history sends the block again. An instruction can still misuse the hosts that the egress policy permits, the tools of the harness and the files of the pod.

## T13. A workload owner clears an incident control

The owner of a workload that an admin stopped or quarantined can try to clear the control, or a person can try to write a different user in the record of the control.

- **Control.** The control is a cluster-scoped `Hold`, not a field of the workload. The chart gives no write role for `holds`, and no role of the chart has an aggregate label, so the Kubernetes roles `edit` and `admin` get no rule. The CRD makes the target, the action, the reason and the user immutable, and the release immutable after it is set. The admission policy `koodam-hold` refuses a user that is not the user of the request, and the delete of a Hold with no release. For the action `Stop`, the controller blocks the gateway key of the target before it stops the pods, and the target does not start again until the release. For the action `Quarantine`, the controller blocks the gateway key, adds a finalizer to the workload and adds the label `koodam.dev/quarantine` to the workload and its children. The admission policy `<release>-quarantine` refuses the delete of a child with the label, a foreground delete of the workload and a change of the label by a user that is not the manager. The policy `<release>-pod-labels` refuses a change of the koodam labels of a pod. The egress proxy refuses each call of the pods of the target.
- **Test.** `test/chart/hold_test.go`, `TestHoldRolesOnlyRead` and `TestHoldPolicy`. `internal/controller/hold_crd_test.go`: "refuses a user that is not the user of the request", "keeps the target, the action, the reason and the user immutable" and "refuses the delete of a Hold with no release". `internal/controller/hold_controller_test.go`: "blocks the key before it deletes the Job, and the run does not start again after the release", "blocks the key before it stops the pod, and starts again with a new key after the release" and "blocks the key before it deletes the objects, with no drain". `test/e2e/hold_test.go`: "stops an Agent run: it blocks the key and leaves no access". `internal/controller/hold_controller_test.go`: "quarantines a run, keeps its Job, and stops the run after the release", "quarantines the Workspace: blocks the key and keeps the pod, then stops and starts again" and "quarantines the versions of an App: blocks the key and keeps the pods, then revokes after the release". `internal/egress/quarantine_test.go`: `TestProxyRefusesAQuarantinedPod`, `TestConnectQuarantineEndsTheTunnel` and `TestQuarantinesProfile`. `test/chart/quarantine_test.go`: `TestQuarantinePolicyRender` and `TestQuarantinePolicyRules`. `internal/controller/hold_controller_test.go`: "keeps a Workspace that is deleted before the reconcile of its quarantine".
- **Residual risk.** A kustomize install needs the folder `config/hold/admission` for the policy. Without the policy, an admin can write a different user. A cluster admin can delete the policy or bind a write role to a namespace user. Only the chart installs the quarantine policies. The quarantine has open limits. A Workspace with no `spec.gateway` that is deleted before the reconcile can lose its pod ([#470](https://github.com/mohanraj00/koodam/issues/470)). An object that got the quarantine label before the install of the policy keeps it ([#483](https://github.com/mohanraj00/koodam/issues/483)). The proxy sees only the calls that go through it.

## T14. A run starts or stops with an approval that is not for it

An Agent with `spec.approval` waits for a signed approval record. A person with no signing key can try to start the run, to stop it, or to use the signed decision of a different run.

- **Control.** The key set, the scope, the function and the maximum age are in the Profile, which only the admin writes. The Agent and the `ApprovalRecord` cannot name a key set. The controller checks a chain of exact hashes: the manifest has one item `request` with the digest of the request document of the run, the snapshot record names the plain SHA-256 of the manifest in a `content` candidate with the scope of the Profile, and the signed decision names the record reference of the snapshot. The request document has the namespace, the name and the UID of the Agent and the SHA-256 of its spec, so a decision does not fit a different Agent, a new Agent with the same name, or a changed spec. The controller checks this binding before the dates and the disposition. Thus only a signed decision for this run can give `Denied` or `Expired`. A record that fails a check keeps the run paused. The `spec.approval` of the Agent is immutable, and the controller does the check again at each start attempt until the Job exists.
- **Test.** `internal/evidence/approval/binding_test.go`: `TestFixtureChains` and `TestBindingRefusals`, with the fixture set of the pinned release. `internal/controller/agent_approval_test.go`: "gives each state of the condition Approval", with "an old signed reject of a different run does not stop the run", "pauses the run again when the spec changes before the Job starts" and "gives the states of the fixture chains of the pinned release". `internal/controller/approval_crd_test.go`: "keeps the spec of an ApprovalRecord immutable". `test/chart/approvalrecord_test.go`, `TestApprovalRecordRoles`.
- **Residual risk.** The check is offline. The controller cannot see a later reject or a suspension at the issuer ([#364](https://github.com/mohanraj00/koodam/issues/364)). After the Job starts, a later reject does not stop the run: use a Hold. A person who can write the Profile, or the status of an Agent, can approve a run. An Agent owner selects if the Agent has `spec.approval`: an admission policy of the platform team can require it. A writer of many `ApprovalRecord` objects for one Agent can keep a valid record out of the 64 records of a check, so the run stays paused: a `ResourceQuota` on `count/approvalrecords.core.koodam.dev` prevents this.

## T15. A client runs a changed or retired model file

The model file server serves the files of the registry items with a `download` key, and a signed manifest for each namespace ([gateway.md](gateway.md#downloadable-model-files)). A mirror, a cache or the network between the server and a client can change a file or give an old manifest.

- **Control.** The operator makes the Ed25519 key and gives the public key to the clients. The server gets the private key from a Secret, and it has no ServiceAccount token, no Kubernetes access and no gateway key. The manifest has the namespace, the digest and the size of each file. It expires after the validity, or at the first `retireAfter` of its items. The reference client checks the signature, the namespace, the expiry, the size and the SHA-256 digest before it moves the file to its path. If a check fails, it keeps the old file and gives a typed reason. The file route accepts only 64 lowercase hex digits of a registry digest that is not retired, and it opens the file in the files directory with `os.Root`.
- **Test.** `internal/modelfiles/modelfiles_test.go`: `TestValidManifest`, `TestWrongSignature`, `TestChangedFile`, `TestWrongSize`, `TestRetiredItem`, `TestManifestChecks` and `TestFileRoute`. `cmd/koodam/model_test.go`: `TestModelFetch` and `TestModelFetchRefusals`. `test/chart/model_files_test.go`: `TestModelFilesServer` and `TestModelFilesRefusals`.
- **Residual risk.** The routes have no caller check. Each client that can connect to the Service can get each manifest and each file that is not retired, and the `namespaces` key limits only the items of a manifest. Put your own access control in front of the Service if a file is not for each caller. A person who can read the Secret can sign a manifest. A client can use a valid manifest until it expires, so a registry change that removes an item has an effect on the clients at most after `modelFiles.manifestValidity`. A key rotation needs a new public key on each client.

## T16. A record keeps the text of a model call

An App can send personal text of its users to a model. A log, a span or a table can keep that text, or an ID of a person.

- **Control.** [records.md](records.md) lists each record on the path of an App model call and the labels that it can have. The chart sets `store_prompts_in_spend_logs` to `false` and refuses the gateway variables that can keep a body.
- **Test.** `test/e2e/app_test.go`: "keeps no body of a model call in a record, and each label only in the records of the page". `test/utils/records_test.go`: `TestSearchRecords` shows that a planted line with a body makes the search fail. `test/chart/render_test.go`: `TestUpstreamKeysRefuseBadItems` and `TestGatewayKeepsNoBody`.
- **Residual risk.** The text of a provider error can have a part of the request, and it goes into the gateway log and the spend record of the failed call ([The text of an error](records.md#the-text-of-an-error)). The labels are in the records that the page names, so they must be opaque IDs. The App, the Gateway API implementation and the model provider have their own logs.

## T17. A sender with no identity overloads an App or the App records the sender

- **Attack.** The operator permits requests with no claim for an App. A sender floods it, sends a large body, or uses its model budget. An App author makes the App open with no decision of the operator, or an operational record keeps the address of the sender.
- **Control.** Only the chart value `apps.anonymous` opens an App, and each item must have a body limit and a rate limit. The check pods apply the limits, and they do not start with no limit. They also limit the time and the number of the open requests. If the operator removes an App from the list, each open check pod stops before a check pod with the claim check starts. They send no address header, no token and no tenant token to the App, so the egress proxy refuses its model calls if the tenant token is on. The span has no address ([anonymous-apps.md](anonymous-apps.md)).
- **Test.** `internal/appclaim/anonymous_test.go`: `TestAnonymousAppGetsNoSender`, `TestAnonymousLimits`, `TestAnonymousNeedsTheLimit`, `TestAnonymousRequestEnds`, `TestAnonymousOpenRequests` and `TestAnonymousConnectionEnds`. `internal/controller/appversion_anonymous_test.go`: `TestAnonymousApp` and `TestAnonymousAppLeavesTheList`. The kind test `permits requests with no claim only for an App of the operator list, in the limits of the App` uses 2 check pods.
- **Residual risk.** One sender can use the full rate of the App, and a sender can send false messages. The access logs of the Gateway and the load balancer are not parts of Koodam, and they can keep the address. If the tenant token is off, the egress proxy does not refuse the model calls of the App, and a sender can use its model budget. Keep the tenant token on in an install that has an anonymous App. During a change of the check pods, the App can get up to 2 times its rate.

## T18. A provider key of a caller leaks or pays for a different call

State: in `main` ([#667](https://github.com/mohanraj00/koodam/issues/667)). No release has this function.

- **Threat.** The provider key of a caller goes into the gateway, a log or a record. Or a call uses the key of a different caller or of the operator.
- **Control.** The egress proxy seals the key before the gateway gets the call. Only the relay can open it, one time and for one provider with one URL. The model entry for caller keys has no operator key, so a call with no correct sealed value fails. The gateway refuses a model call that names this entry, because only the gateway hook selects it. The gateway does not use the hook for a token count, and the relay refuses such a request. The relay gives a typed reason and no text of the provider. [gateway.md](gateway.md#a-provider-key-of-the-caller) has the full path.
- **Test.** `internal/callerkey/callerkey_test.go` and `internal/egress/callerkey_test.go`. `tests/test_caller_key_hook.py`. `test/e2e/caller_key_test.go` makes the calls on a kind cluster with a random key for each call. Then it searches the pod logs, the egress spans and the gateway database for each key and its hash.
- **Residual risk.** The key is in the memory of the App, the egress proxy and the relay during the call. A person who controls one of them can read it. The App can send the key of one caller with the call of a different caller, and Koodam cannot find this.

## T19. One caller uses the quota of its tenant, or its record stays too long

State: design for [#666](https://github.com/mohanraj00/koodam/issues/666). No release has this function.

- **Threat.** One caller uses the full quota of a tenant, so the other callers get refusals. Or the code in an App pod makes the gateway count a call for a different caller. Or a record shows the activity of a caller after the period.
- **Control.** The signed tenant token has the caller label, and the egress proxy sets the caller of a model call only from this token. The gateway refuses a caller at its limit. The record of a caller has only a count and a spend, and it goes at the end of the period. [tenants.md](tenants.md#the-limits-of-a-caller) has the rules.
- **Residual risk.** An App can use the token of one caller for a different caller until the token expires. Calls at the same time can go above the limit. A backup, the audit log and the App ingress spans can keep a caller label after the period. A person who can read the status of a `TenantQuota` can see the use of each caller in the current period.

## T20. A person or an alert stops an App, or a stopped App gets a request

State: design for [#665](https://github.com/mohanraj00/koodam/issues/665). No release has this function.

- **Threat.** A person with the stop Role gets more access to the App. Or a false alert stops an App. Or a stopped App continues to get requests.
- **Control.** The stop is a separate object, so its Role has no access to the App, the pods, the logs or the Secrets. An admission policy makes sure that the sender in the object is the real user. The receiver needs a token, and only the operator list gives the App for an alert name. A route of a stopped App goes only to the responder. [app-stop.md](app-stop.md) has the rules.
- **Residual risk.** A person with the Role can stop or start each App in the namespace. A person with the token of the receiver can stop each App in the list. With no claim check, an open connection can continue. The App pods continue to run, and they can make model calls.

## Out of scope

- The security of LiteLLM, PostgreSQL, Kubernetes and the model providers.
- A cluster operator who acts against the users.
- The harness binaries. The init container checks the sha256 of each download, but Koodam does not review the harness code.
