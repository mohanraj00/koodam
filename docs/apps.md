# Apps

Release: v0.8.0.

An `App` is an application that serves clients. Each `AppVersion` of the App is a Deployment and a Service, with its own gateway key. The API is `v1beta1`, and the App parts are off by default.

## Install

Set `apps.enabled=true` in the chart. The chart then installs the `App`, `AppVersion` and `TenantQuota` CRDs, the App role and the admission policy of the AppVersion, and the manager runs the App controllers. Helm keeps the App CRDs on an uninstall.

An endpoint of an App needs a Gateway API implementation in the cluster, with the `HTTPRoute` of the standard channel. The chart does not install one. Koodam has no router: the Gateway API implementation moves the traffic. The kind test of this repository uses Envoy Gateway. [An App with a public HTTPS address](app-https.md) has the steps for the Gateway, the certificate and the DNS record, and the controls that must be on before that. [Browser sign-in for an App](app-signin.md) puts an OIDC sign-in in front of the claim check.

## An App with 2 versions

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: App
metadata:
  name: shop
spec:
  drainSeconds: 300
  endpoints:
  - name: web
    gateway:
      name: public
    port: http
    versions:
    - name: shop-v1
      weight: 80
    - name: shop-v2
      weight: 20
---
apiVersion: core.koodam.dev/v1beta1
kind: AppVersion
metadata:
  name: shop-v1
spec:
  appRef:
    name: shop
  budgetPerDay: "5"
  template:
    model: my-model
    podTemplate:
      spec:
        containers:
        - name: app
          image: registry.example.com/shop:v1
          ports:
          - name: http
            containerPort: 8080
          readinessProbe:
            httpGet:
              path: /healthz
              port: http
```

The second version `shop-v2` has the same form. The `Gateway` with the name `public` must permit routes from the namespace of the App.

## Models and the gateway key

- `template.model` is one gateway model. `template.models` is a list of gateway models. Use one of the two forms.
- With a model, the version gets one gateway key with `budgetPerDay`. The key permits only the declared models, and the gateway refuses a call to a different model. The `app` container gets the gateway address in `KOODAM_GATEWAY_URL`, the first model in `KOODAM_GATEWAY_MODEL`, each model in `KOODAM_GATEWAY_MODELS` with a comma between them, and the path of the key file in `KOODAM_GATEWAY_KEY_FILE`.
- With no model, the version gets no key, no key file and no budget. `budgetPerDay` is not permitted. The version still gets its Role, its Service and its traced egress, and it does not count for `maxLiveVersions`.

## Cost groups

Set the label `koodam.dev/cost-group` in `metadata.labels` of the App. Each new AppVersion uses this value for its gateway key. A label on the AppVersion does not set the cost group. An empty value is the same as no label.

The value must be in `spec.costGroups` of the Profile bound to the namespace. Before the controller makes a key, it checks the value. If the value is not permitted, the AppVersion has `GatewayKey=False` with the reason `CostGroupNotAllowed`. It gets no key Secret and no Deployment. The controller checks again. Fix the App label or the Profile to let the version start.

The controller saves the value in `status.costGroup` before it makes the key, and adds `costGroup` to the gateway key metadata if the value is not empty. A later change of the App label or the Profile does not change the saved group or the group of the key. A version with no model has no key and no cost group.

## Admission checks

A `ValidatingAdmissionPolicy` holds the checks of an AppVersion that the CRD cannot hold:

- After the version has a gateway key, or after the controller started to make its objects (the condition `Started`), `spec.template` cannot change. A later failure does not remove this lock. To change the template, make a new AppVersion. `replicas`, `scale`, `budgetPerDay` and `lifecycle` can change.
- The name of the AppVersion is a DNS label with 60 characters or fewer, and `spec.appRef.name` has 63 characters or fewer.
- Each port of the `app` container has a name and the TCP protocol, with no host port.
- The admission policy permits `template.rules` in the namespaces of an install with `apps.apiServerEgress` set to a list with rules. An AppVersion with stored rules can keep them when this value is empty. Updates that leave the template the same can still succeed.

## Endpoints and weights

The App controller makes one `HTTPRoute` for each endpoint, with the name `kd-<app>.<endpoint>`. Each backend is the Service `kd-<version>` with the weight of the version. A version that cannot get a new session has the weight 0 in effect. `status.endpoints` of the App shows the weights in effect and the route state:

| Route state | Meaning |
|---|---|
| `Accepted` | Each parent Gateway accepted the route. |
| `Pending` | No Gateway controller accepted the route at this time. |
| `NotAccepted` | A Gateway refused the route or a backend. |
| `NoGatewayAPI` | The cluster does not have the `HTTPRoute`. |
| `NameConflict` | An `HTTPRoute` with the route name is not from this App. |
| `Refused` | The API server refused the route. |

## Sessions

A request with the header `Koodam-App-Version: <version>` goes to that version only, if the version has a weight of more than 0 in the spec of the endpoint. A retiring version with such a weight keeps this rule for the drain time. The header is not proof of a session: each caller can send it. A version with the weight 0 gets no traffic, also while it retires. The app container has the name of its version in the env variable `KOODAM_APP_VERSION`. Thus the app can give the name to its client, and the client sends the header to stay on the version. Koodam does not use the session persistence of the Gateway API, because it is not in the standard channel.

## Scale a version on its load

With `spec.replicas`, a version has a fixed number of pods. With no `replicas` and no `scale`, it has 1 pod. Set `spec.scale` to make the number of pods follow the load. You cannot set `replicas` and `scale` together.

```yaml
spec:
  scale:
    minReplicas: 2       # default 1
    maxReplicas: 10
    metric:
      pods:
        name: requests_in_flight
        averageValue: "8"
```

- The controller makes one `HorizontalPodAutoscaler` with the version name. It targets the Deployment of the version. The autoscaler sets the replicas of the Deployment, and the controller keeps them.
- `metric` has one member. `cpu.averageUtilization` is the target CPU use of each pod, as a percent of its CPU request. The cluster needs the resource metrics API, for example metrics-server, and the `app` container needs a CPU request.
- `pods` scales on a metric that each pod of the version exports, for example the requests in flight or the queue depth. `name` is the metric name in the custom metrics API, and `averageValue` is the target for each pod. A pod metric needs a custom metrics adapter that the platform team installs, for example the Prometheus Adapter. Koodam does not install an adapter. With no adapter, the autoscaler cannot read the metric and does not change the replicas.
- A version with the weight 0 and no session gets no load, so the autoscaler brings it to `minReplicas`.
- While a version retires, the controller sets the maximum of the autoscaler to `minReplicas`. Thus the load of old sessions cannot keep a retired version large.
- The tenant rate of each pod (see [Tenants](#tenants)) uses `maxReplicas`. Thus the pods of a version never give a tenant more than its rate together. With fewer pods than `maxReplicas`, a tenant gets less than its rate.
- If you remove `scale`, the controller deletes the autoscaler, and the Deployment gets `replicas` again.

## The evidence gate

An AppVersion can have an evidence gate. A gated version gets traffic only after the controller accepts a sealed result of a Nookku gate run with the verdict `pass`. [evidence-gate.md](evidence-gate.md) has the design, the check and the threat model.

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: AppVersion
metadata:
  name: shop-v2
spec:
  appRef:
    name: shop
  gate:
    nookku:
      image: registry.example.com/shop-gate@sha256:...
      root: /project
      gateFile: gates/release.json
      deadlineSeconds: 1800
  template:
    podTemplate:
      spec:
        containers:
        - name: app
          image: registry.example.com/shop@sha256:...
          ports:
          - name: http
            containerPort: 8080
          readinessProbe:
            httpGet:
              path: /healthz
              port: http
```

- `spec.gate` is immutable. You cannot add it, change it or remove it after create.
- The image of the `app` container must have a `sha256` digest. If not, the condition is `Evidence=False/ImageNotPinned`.
- The gate image has `python3` with the Nookku package, the Nookku project in `root`, and the gate file `gateFile` in that project. The path of the gate file is relative to `root`. Name the gate image by digest, because the gate trusts the code of this image.
- The project has its egress answer in `.nookku/egress.json`. Nookku accepts an answer only for 30 minutes, so the gate Job registers this file before the run. With no answer, Nookku runs no test, and the condition is `Evidence=False/NotVerified`.
- The entries of the project send the test messages to the address in the env variable `KOODAM_GATE_TARGET`. The value is a host and a port: the Service of the version and the first port of the `app` container. An entry speaks the agent contract of Nookku on stdin and stdout. [test/e2e/testdata/gate](../test/e2e/testdata/gate) has a small example of a gate image.
- `deadlineSeconds` is the maximum time of the gate Job. The default is 1800.
- To use more than one gate file, set `releaseGates` in place of `gateFile`: a list of 1 to 200 paths. The version passes only if each gate file passes. The gate image must have Nookku 1.1.0 or later, and two gate files must not have the same bytes. `deadlineSeconds` is then the time for all gate files together. [evidence-gate.md](evidence-gate.md#the-release-form) has an example.
- If the app loads content by digest at run time, set `spec.gate.contentDigest` to the `sha256:` digest of the content. The controller adds it to the subject, so a version with the same image and new content needs a new gate run. The controller does not check that the app loads this content. The app must load content only by the declared digest.

The controller does these steps:

1. It waits until each pod of the version is Ready.
2. It makes the Job `kd-<version>-gate`. If this name has more than 63 characters, the Job gets a short form of the name with a hash. The Job runs `nookku gate run` with the subject of the version, and then `nookku gate verify`. With `releaseGates`, it runs each gate file, then `nookku gate release`, and then `nookku gate release verify`. The gate pod has no ServiceAccount token, no gateway key and no Secret. A NetworkPolicy lets the pod reach only the pods of the version and the cluster DNS in `kube-system`.
3. It reads the short report of the verify step from the pod status, and compares the subject of the report with the subject that it computes again.
4. It writes the record to `status.evidence` one time, and sets the condition `Evidence`.

The condition `Evidence` of the AppVersion has these states:

| Status | Reason | Meaning |
|---|---|---|
| `Unknown` | `Waiting` | Not all pods of the version are Ready. |
| `Unknown` | `Running` | The gate Job runs. |
| `True` | `Passed` | The controller accepted a record with the verdict `pass`. |
| `False` | `Failed` | The controller accepted a record with the verdict `fail`. |
| `False` | `NotVerified` | The result cannot be used, the report does not parse, or the verdict does not agree with the exit code. |
| `False` | `Inconclusive` | A cause outside the app made the gate run inconclusive. |
| `False` | `SubjectMismatch` | The subject of the report, or of a stored record, is not the subject of this version. |
| `False` | `JobFailed` | The gate Job failed after its retries, or its deadline ended. |
| `False` | `ImageNotPinned` | The image of the `app` container has no digest. |

- Only `True/Passed` gives the version the weights of the spec. In each other state the version has the weight 0 in effect, `status.endpoints` of the App shows the weight 0, and the header `Koodam-App-Version` sends no request to the version. Thus the old version keeps its traffic.
- Each `False` state is terminal. The template is immutable, so a new run tests the same code. To test again, make a new AppVersion.
- A version with no `spec.gate` has no condition `Evidence`, and its weights work as before.
- The full `result.json` of the gate run, or the release record, is in the log of the `verify` container of the gate pod.

The gate has these limits:

- If the signed claim check is on, the Service of the version refuses a request with no claim. The gate pod has no claim, so the entries of the gate project must get a claim from a different source. [#354](https://github.com/mohanraj00/koodam/issues/354) tracks this.
- The controller has no watch on NetworkPolicy. If a user deletes or changes the policy of the gate pod, the controller restores it at the next reconcile, and the gate Job can end before that ([#359](https://github.com/mohanraj00/koodam/issues/359)).
- The egress rule of the gate pod names port 53 of the namespace `kube-system`. A cluster DNS at a different location is not in the rule, and then the gate fails closed.

## The signed claim check

The operator can require a signed claim for each request to an App. The claim is a JWT from one issuer. The check is on for each App of the cluster when the chart has an issuer:

```yaml
apps:
  enabled: true
  claimCheck:
    issuer: https://issuer.example.com
    audience: shop
    callerClaim: sub
    tenantClaim: tenant
    jwks: '{"keys":[...]}'
```

Then each AppVersion gets a claim check in its own pods, in front of the pods of the App:

- The check pods are in the check namespace, `apps.claimCheck.namespace`. The default is the namespace of the install with the suffix `-checks`. The chart makes it, and only the operator has access to it. Each object of the check of a version has the name `kd-<UID of the AppVersion>` and the labels `koodam.dev/claim-namespace`, `koodam.dev/claim-app` and `koodam.dev/claim-app-version`.
- The route sends each request to the Service of the check, and the check sends a permitted request to the Service `kd-<version>` of the version. The weights do not change. The route uses a Service of a different namespace, so the cluster must have the `ReferenceGrant` kind of the Gateway API.
- The number of check pods is `spec.replicas` of the version, or `spec.scale.maxReplicas` for a version with a scale, with a maximum of 10. The value 10 is a selected value, not a measured one, and no chart value changes it. The ResourceQuota of the namespace of the App does not count these pods. Thus the versions of one namespace have a maximum of 100 check pods together. The value 100 is a selected value, not a measured one, and no chart value changes it. A new version that does not fit waits with the reason `ClaimCheckFull`. It has no pods, and the route sends no request to it. The controller tries again each 30 seconds, and the version starts after other versions stop or get fewer replicas. If a version that serves asks for more check pods than the maximum permits, it keeps the number of its check pods and gets each other change. `Provisioned` then has the reason `ClaimCheckFewer`. The two maximums count the replicas of the check Deployments. While check pods start or stop, for example after a change of `jwks`, the number of pods can be higher for a short time. During an update of an App, the old version and the new version have check pods at the same time. Thus an update needs free places for the new version. In a full namespace, the old version serves and the new version waits. Then lower `spec.replicas` or `spec.scale.maxReplicas` of a version, or set `spec.lifecycle: Retiring` on a version that gets no traffic. For a smaller total, add the key `count/appversions.core.koodam.dev` to the ResourceQuota of the namespace. The check pods use the node selector, the tolerations and the node affinity of the pods of the App.
- If no check pod can serve, each request fails. A request does not get to the App with no check. No container of the App shares a port with the check, so the App cannot receive a request in its place.
- The app must listen on the pod IP, or on all interfaces, on each declared port. An app that listens only on the loopback address gets no request from the check.
- The check accepts the algorithms RS256 and ES256 only. It verifies the signature with the keys of `jwks`, and it checks `iss`, `aud`, `exp` and `nbf`.
- A request with no valid claim gets the status 401. It does not get to the `app` container.
- The `app` container does not get the token. It gets the caller label in the header `Koodam-Caller`, and the tenant label in `Koodam-Tenant` if `tenantClaim` is set. A caller cannot set these headers. The check can give it more claims, see [Selected claims](#selected-claims).
- With a tenant claim, the `app` container also gets a tenant token in the header `Koodam-Tenant-Token`. The app must send this header with each model call. See [tenants.md](tenants.md#the-tenant-token).
- The check writes one JSON line for each request to its log: the time, the App, the version, the method, the status, the outcome and the 2 labels. The line has no token, no path and no header. With [protected records](protected-records.md), the line has no labels.

`jwks` has the public keys of the issuer. A change of `jwks` starts the manager again, and then each AppVersion gets new check pods. The pods of the App stay. A JWKS URL is not in this step.

The check protects a version only if the version has its NetworkPolicy. The policy permits ingress from the check pods of the version only. Thus the claim check needs `egressProxy.enabled`: the chart refuses an issuer with no egress proxy, and the manager does not start with the claim flags and no egress proxy flags. The condition `ClaimCheck` of the AppVersion shows the state: `True` with the reason `Enforced`, `False` with the reason `NoNetworkPolicy` if the policy does not exist, `False` with the reason `Anonymous` for an [anonymous App](#an-app-with-no-claim-check), `False` with the reason `NotApplied` if the objects of the version stay from an earlier template, `False` with the reason `OldPath` while a version from a release with the check in the App pod serves on its old path, or `False` with the reason `OldPods` while a pod from such a release stays.

The check in its own pods adds a network hop between the check and the App. The kind test `measures the same check in the pod of the app and in its own pod` in `test/e2e/claim_hop_test.go` compares the two locations. It sends 5 rounds of 1000 requests to each check, with one connection. These are the medians of the 5 rounds on commit `9a79a23` ([results](results/app-claim-check-hop.json)):

| | Check in the pod of the App | Check in its own pod |
|---|---|---|
| p50 | 0.508 ms | 0.527 ms |
| p95 | 0.588 ms | 0.604 ms |
| p99 | 0.717 ms | 0.725 ms |

All the pods were on one node of a kind cluster in CI. Thus the numbers do not include the network between two nodes. They also do not show the time with many connections.

The JWKS has public keys only. The manager refuses a JWKS with private or symmetric key material, because it copies the document into an annotation of each check pod.

The kubelet sends the probes of the `app` container directly to that container, with no claim.

With `apps.claimCheck.zoneClaim`, the check also refuses a caller of a different zone with the status 403 and the reason `ZoneMismatch`. [zones.md](zones.md) has the rules.

### An App with no claim check

The operator can permit requests with no claim for a selected App, with `apps.anonymous`. The App keeps its check pods, which limit the size and the rate of the requests and remove the address of the sender. An App author cannot turn off the check. See [anonymous-apps.md](anonymous-apps.md).

### Selected claims

The `app` container does not get the token. If an App needs more claims, for example the roles of the caller, name them in `apps.claimCheck.claimHeaders`. The default is an empty list, and then the App gets no more claims.

```yaml
apps:
  claimCheck:
    claimHeaders:
    - claim: roles
      header: Koodam-Claim-Roles
      required: false
```

With this list, a token with `"roles": ["desk", "reader"]` gives the App the header `Koodam-Claim-Roles: desk,reader`.

- **The list.** It has a maximum of 8 entries. `claim` is the name of a claim at the top level of the token, with a maximum of 253 bytes. `header` is `Koodam-Claim-` and a name of letters, digits and hyphens, with a maximum of 64 bytes for the full name. The name after the prefix cannot start or end with a hyphen. Two entries cannot have the same header. The case of the letters makes no difference. Two entries cannot have the same claim. If the list is not valid, the manager does not start.
- **The value.** The claim is a text or a list of texts. The header has one text as it is, or the texts of a list in the order of the token with a comma between them and no space. Split the value at each comma. A text with no list gives the same header as a list with one text.
- **The characters.** Each text has 1 or more printable ASCII characters. It has no comma, and no space at its start or its end.
- **The limits.** A list has a maximum of 64 texts, and the header value has a maximum of 2048 bytes. The check accepts a token of 8 KiB or less, so all the values together are also below 8 KiB. The server of the App must accept headers of this size.
- **A refusal.** If a claim breaks one of these rules, the request gets the status 401. This applies also to an optional claim. The check does not cut or change a value.
- **An absent claim.** If the token does not have the claim, or if its list is empty, the App gets no header. With `required: true`, the request gets the status 401.
- **The headers of the caller.** The check removes each header with the prefix `Koodam-Claim-` from the request, also a header that is not in the list. It compares the names with no difference between a hyphen and each other character that is not a letter or a digit. Thus it also removes `Koodam_Claim_Roles`, because some servers read the two names as one variable. The rule is the same for an HTTP trailer.
- **The span.** A span has no selected claim. It shows a refusal with the outcome `claim-value` or `claim-missing` ([app-ingress-spans.md](app-ingress-spans.md#outcomes)).

Koodam does not read a role. The App decides what a role can do. A change of the list gives new check pods, and the pods of the App stay. A role in a token stays until the token expires, so the issuer must give tokens with a short life.

## Tenants

A `TenantQuota` gives one tenant label of the signed claim a quota for each period and a rate limit. [tenants.md](tenants.md) has the API and the state of the work.

## Retire a version

Set `spec.lifecycle: Retiring` on the AppVersion. This change is terminal.

1. The version gets no new session. Its weight in effect is 0.
2. For `spec.drainSeconds` of the App, the version keeps its pods and its key. A client with the version header stays on the version.
3. At the end of the drain time, the controller blocks the key. Then it deletes the pods, the autoscaler and the other objects of the version.

Koodam cannot see a session, so the end of the drain time is the end of the sessions. A delete of the AppVersion does not wait for the drain time.

## Rotate the gateway key

A version keeps one gateway key for its life. To rotate the key, make a new version with the same template, move the weight to it, and retire the old version. The drain time of the App is the overlap: the old key stays valid for `spec.drainSeconds`, and then the controller blocks it.

1. Make the new version with the spec of the old version and a new name. For example, with `jq`:

   ```sh
   kubectl get appversion shop-v2 -o json \
     | jq '{apiVersion, kind, metadata: {name: "shop-v3"}, spec: (.spec | del(.lifecycle))}' \
     | kubectl create -f -
   ```

2. Wait for the key and the pods of the new version:

   ```sh
   kubectl wait appversion/shop-v3 --for=condition=GatewayKey --timeout=5m
   kubectl rollout status deployment/kd-shop-v3
   ```

   If the version has `spec.gate`, also wait for its gate run to pass. The condition `Evidence` becomes `True` only with the reason `Passed`:

   ```sh
   kubectl wait appversion/shop-v3 --for=condition=Evidence --timeout=30m
   ```

   If the gate fails, stop here. Do not do steps 3 and 4. The old version keeps the traffic and its key.

3. Add `shop-v3` with a weight to each endpoint of the App, in `spec.endpoints[].versions`. A version gets its weight only after it has its key, so a request never goes to a version with no key. Then make sure that `status.endpoints[].weights` of the App shows a weight above 0 for `shop-v3` in each endpoint:

   ```sh
   kubectl get app shop -o jsonpath='{range .status.endpoints[*]}{.name}{": "}{.weights}{"\n"}{end}'
   ```

4. Retire the old version only after step 3. A retiring version gets no new session, so if the new version has the weight 0 in effect, new sessions have no backend:

   ```sh
   kubectl patch appversion shop-v2 --type=merge -p '{"spec":{"lifecycle":"Retiring"}}'
   ```

5. At the end of the drain time, the old version has `Revoked=True`, and its key is blocked:

   ```sh
   kubectl wait appversion/shop-v2 --for=condition=Revoked --timeout=1h
   ```

The status shows the alias of each key, never the value: `kubectl get appversion shop-v2 shop-v3 -o custom-columns=NAME:.metadata.name,KEY:.status.keyAlias`.

Rules:

- The retiring version keeps its key in the drain time, so it counts for `spec.maxLiveVersions`. The App needs 2 or more, which is the default.
- In the drain time, the 2 versions each have a `budgetPerDay`. Thus the spend of that day can be the sum of the 2 budgets.
- A client that sends the version header of the old version stays on it until the end of the drain time. After the block, its model calls fail. Set `spec.drainSeconds` to the longest session.
- A version with an evidence gate gets traffic only after its gate run passes. The old version keeps the traffic until then only if you do not retire it. Thus do step 4 after the gate passes and the new version has its weight.
- The new version gets new pods. An app that reads the key file one time at its start is correct, because a key never changes in a pod.

A rotation in one version, with no new pods, is tracked in [#441](https://github.com/mohanraj00/koodam/issues/441).

The kind test `rotates the gateway key of a 2-replica version with no failed call` in `test/e2e/app_test.go` sends model calls through the route of the Gateway without a stop, while it adds the new version, moves the weight, retires the old version and blocks its key. It expects no failed call ([results](results/app-key-rotation.json)).

## Egress

With the egress proxy of the chart, name each namespace of the Apps in `workspace.networkPolicy.namespaces`. The proxy gives an App pod an identity only in a named namespace, and it refuses each call of a pod with no identity. The chart refuses `apps.enabled` with `egressProxy.enabled` and an empty list.

With the egress proxy, each AppVersion gets a NetworkPolicy and the condition `TracedEgress` is `True`. The policy permits egress to the proxy. It permits no ingress by default. Set `apps.ingressNamespaces` to the namespace of the Gateway data plane. Pods of that namespace can then send traffic to the ports of the `app` container.

Set `apps.apiServerEgress` to egress rules for the API server endpoint addresses to permit Kubernetes API calls from an App pod. This value needs `egressProxy.enabled` and `apps.sharedResources`. The chart gives the rules to the manager with `--app-api-server-egress` and permits `template.rules` in its watched namespaces. The manager adds the egress rules only to versions with `template.rules`. For such a version, the condition `TracedEgress` is `True` with the reason `ProxyAndAPIServer`, because the calls to the API server have no span. Each rule needs a port, and each peer must be an `ipBlock` with one address (`/32` or `/128`). The manager refuses other rules. From v0.7.0, the manager also refuses a peer with a loopback, link-local, unspecified, multicast or cloud metadata address. With an empty list, the admission policy refuses new templates with rules, and the NetworkPolicy permits egress only to the proxy. For a non-Helm install, set the flag and configure the `apiServerEgress` variable of the admission policy for the same namespaces.

[Secrets from an external secret manager](external-secrets.md) has the steps to keep the values of an App in an external source.

With the egress proxy, the containers of an App pod start after the egress part of the NetworkPolicy of the version is active. [The start guard](traced-egress.md#the-start-guard) gives the added start time, the condition `StartGuard` and the limits. An added NetworkPolicy must not permit TCP port 8081 of the proxy pods.

The proxy does not carry database traffic, and the NetworkPolicy of the version blocks it. [An App with a database](app-database.md) has the steps for a database in the cluster and for a database at a fixed address.

## Errors

| Object | Condition and reason | Meaning |
|---|---|---|
| App | `routeState: NoGatewayAPI` | The cluster has no HTTPRoute CRD. |
| App | `routeState: NotAccepted` or `Pending` | A Gateway refused the route, or no Gateway accepted it yet. |
| App | `routeState: NameConflict` | An HTTPRoute of that name belongs to a different owner. |
| AppVersion | `Provisioned=False`, `AppNotFound` | The App of `spec.appRef` does not exist. |
| AppVersion | `Provisioned=False`, `LiveVersionsFull` | The App has `maxLiveVersions` live versions. |
| AppVersion | `Provisioned=False`, `ClaimCheckFull` | The check pods of the version do not fit in the maximum of 100 for its namespace. |
| AppVersion | `Provisioned=True`, `ClaimCheckFewer` | The version serves with fewer check pods than it asks for, because of the same maximum. |
| AppVersion | `GatewayKey=False`, `CostGroupNotAllowed` | The Profile does not permit the cost group. |
| AppVersion | `Evidence=False`, `Failed`, `Inconclusive`, `NotVerified`, `SubjectMismatch` or `ImageNotPinned` | The gate did not pass. The weight stays 0. |
| AppVersion | `TracedEgress=False`, `NoEgressPolicy` | No egress policy selects the pods. |

The API server refuses `replicas` with `scale`, a change of `spec.appRef`, a change from `Retiring` back to `Active`, and a pod template with no container `app`.
