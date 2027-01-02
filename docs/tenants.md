# Tenants

Release: v0.8.0.

A tenant is a client group of an App. The tenant label comes from the signed claim that the claim check of the App verifies ([apps.md](apps.md#the-signed-claim-check)). A tenant label has scope within one namespace. A `TenantQuota` gives the label in its namespace a quota for each period and a rate limit. The label identifies the quota, the rate limit and the spend group. The application isolates the data of its tenants.

## What is active

- The `TenantQuota` API is in `main`. The chart installs its CRD with `apps.enabled=true`.
- The claim check can refuse a tenant from a limits file. See "The refusals of the claim check".
- With `apps.enabled`, the TenantQuota controller makes the gateway customer of each tenant label and writes the use to the status. See "The gateway customer" and "The controller".
- With a tenant claim, the tenant token binds each model call of an App pod to the tenant of a request. See "The tenant token".
- With a tenant claim (`apps.claimCheck.tenantClaim`), each check pod of an AppVersion gets the limits file of its tenants. Then the claim check refuses a tenant above its rate, a tenant at its quota and, if the chart says so, an unknown tenant. See "The limits file" and "A tenant with no TenantQuota".
- `koodam usage --by tenant` shows the use of each tenant of a namespace. See "The spend report".

## The TenantQuota spec

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: TenantQuota
metadata:
  name: acme
  namespace: shop
spec:
  tenant: acme
  appRef:
    name: shop
  period: Day
  requests: 10000
  spend: "5"
  rateLimit:
    requestsPerSecond: "5"
    burst: 10
```

| Field | Rule |
|---|---|
| `tenant` | Necessary. The tenant label of the signed claim, with 1 to 253 characters and a maximum of 253 bytes in UTF-8. You cannot change it after create. The API refuses the reserved label `koodam-no-tenant`. |
| `appRef.name` | Optional. The App that the rate limit and the claim check refusals apply to. With no value, they apply to each App of the namespace. |
| `period` | `Hour` or `Day`. The default is `Day`. The gateway sets the start of each period. |
| `requests` | Optional. The maximum count of model calls of the tenant in one period. The minimum is 1. |
| `spend` | Optional. The maximum spend of the tenant in one period, in the currency of the gateway price table. It must be more than zero. |
| `rateLimit.requestsPerSecond` | Necessary with `rateLimit`. A quantity more than zero, for example `"5"` or `"500m"`. |
| `rateLimit.burst` | Optional. The count of requests that the tenant can send at one time. With no value, it is the rate, with a minimum of 1. |

A `TenantQuota` with no limit only makes the tenant label a known tenant.

Use one `TenantQuota` for each tenant label in a namespace. Two namespaces can use the same label with separate limits and usage counts.

[config/samples/core_v1beta1_tenantquota.yaml](../config/samples/core_v1beta1_tenantquota.yaml) is an example.

## The status

| Field | Meaning |
|---|---|
| `conditions` | `Ready` shows that the gateway has the customer of the tenant with the limits of the spec. `QuotaExceeded` shows that the tenant is at a limit of the current period. |
| `periodEnd` | The time when the gateway starts the next period of the tenant. |
| `requests` | The count of model calls of the tenant in the current period. |
| `spend` | The spend of the tenant in the current period. |
| `observedTime` | The time when the controller last wrote a change of the status. |

## The refusals of the claim check

Each pod of the claim check reads the limits of the tenants from a file, and it reads the file again each 10 seconds. A file that is not valid keeps the last valid limits. The container does not start with a file that is not valid.

The check examines a request after it verified the signed claim:

| Reason | Status | Condition |
|---|---|---|
| `UnknownTenant` | `403` | The file does not name the tenant label, and the file refuses an unknown tenant. |
| `TenantQuotaExceeded` | `429` | The file marks the tenant at its limit of the current period. |
| `TenantRateLimited` | `429` | The token bucket of the tenant is empty. The header `Retry-After` gives the seconds until the next token. |
| `ReservedTenant` | `403` | The claim has the reserved label `koodam-no-tenant`. The check refuses it also with no limits file. |
| `CallerQuotaExceeded` | `429` | The file marks the caller at its limit of the current period. |
| `CallerRateLimited` | `429` | The token bucket of the caller is empty. `Retry-After` has the same meaning. |

- The answer has the reason in the header `Koodam-Reason` and in the body. The app container does not get a refused request.
- The ingress span of the request has the reason as its `outcome`, with the caller label and the tenant label ([app-ingress-spans.md](app-ingress-spans.md)).
- Each pod has its own token bucket for each tenant. A refused request uses no token, and the limit of one tenant has no effect on a different tenant.
- A request with no tenant label has no tenant limit. This occurs only if the claim check has no tenant claim.

## The limits file

With `apps.claimCheck.tenantClaim`, the controller writes one ConfigMap for each AppVersion, with the name `kd-<UID of the AppVersion>` in the check namespace ([apps.md](apps.md#the-signed-claim-check)). Each check pod of the version mounts it as its limits file.

- The file has each `TenantQuota` of the namespace of the version that applies to its App: a `TenantQuota` with no `appRef`, or with the `appRef` of the App. A tenant label of a different App or a different namespace is an unknown tenant for the version.
- The number of check pods of a version is its `spec.replicas`, or its `spec.scale.maxReplicas`, with a maximum of 10. Each check pod gets the rate divided by the number of pods that share it. The burst of a pod is the burst divided by this number, to the next full number, with a minimum of 1. Thus the sum of the bursts can be more than the burst of the tenant.
  - The number is the sum of the check pods of the version and of each other version of the App with a weight above 0 in the spec of an endpoint. A caller can select each such version with the header `Koodam-App-Version`. Thus the rate is for the App, and a tenant does not get it one time for each version.
  - A version with a complete revoke has no check pods, so it is not in the sum.
  - If the check pods of the versions are not in proportion to their weights, for example because one version is at the maximum of 10, a tenant gets less than its rate. The same applies if a version has fewer check pods than it asks for (`ClaimCheckFewer`).
  - Each pod has its own token bucket, so a tenant can get one request from each pod at one time. This can be more than the burst of the `TenantQuota`. The rate over time stays correct. [#428](https://github.com/mohanraj00/koodam/issues/428) has the work for a burst that the pods share.
  - A `TenantQuota` with no `appRef` applies to each App of the namespace, and each App gives the tenant the full rate. For a rate of one App, set the `appRef`.
- The file has the mark of the condition `QuotaExceeded`. While the mark is set, the claim check refuses each request of the tenant with `TenantQuotaExceeded`. Only the status `True` sets the mark. The status `Unknown` (the reason `RequestCountCapped`) sets no mark.
- A change of a `TenantQuota`, of its mark, of the weights of the App or of `spec.replicas` of a version of the App changes the ConfigMap. The kubelet then updates the file in the check pods, and the check reads it again. This can take more than 1 minute. The pods do not start again.
  - The pods do not read a new file at the same time. A new pod starts with the new, smaller rate. A pod that runs keeps its old rate until it reads the new file. Thus, after a new version gets a weight or a version gets more replicas, a tenant can get more than its rate for this time. Only a change of the App or of a version starts this time, and a tenant cannot make such a change. [#428](https://github.com/mohanraj00/koodam/issues/428) has the work for a limit that the pods share. See "How exact the limits are".
- A ConfigMap has a maximum of 1 MiB. This is space for some thousand tenants of one App. The labels of the callers at their limit can use 256 KiB of it. If there are more, the claim check does not refuse the requests of the other callers, and the gateway refuses their model calls.
- The mark comes from the gateway count of the tenant, so the mark is only as correct as that count:
  - With the tenant token, the gateway counts a model call of an App pod only for the tenant of a token. An app can use the token of a tenant for a model call of a different request until the token ends. Thus an app can add to the count of a tenant that sent a request in that time, and to no other count.
  - With `apps.claimCheck.tenantToken=false`, the code in the pod selects the customer ID of each model call. An app can then fill the quota of a tenant with the calls of a different tenant, and the claim check refuses the requests of the first tenant.
  - The rate limit of the claim check does not use the gateway count. See "The tenant token" for the other limits.
- Without a tenant claim, the claim check has no tenant label, and a pod gets no limits file.

## A tenant with no TenantQuota

By default, the claim check accepts a tenant label with no `TenantQuota`, with no limit. The chart can change this:

```yaml
tenants:
  defaultQuota:
    rateLimit:
      requestsPerSecond: "5"
      burst: 10
  refuseUnknown: false
  usageInterval: 30s
  usageWorkers: 8
```

- `tenants.defaultQuota.rateLimit` gives such a tenant a rate limit. Each tenant label has its own token bucket. The gateway has no customer for such a tenant, so it has no quota for each period.
- `tenants.refuseUnknown: true` refuses such a tenant with the status 403 and the reason `UnknownTenant`. Then `defaultQuota` has no effect.
- `tenants.usageInterval` is the time between 2 reads of the use from the gateway.
- `tenants.usageWorkers` is the maximum count of tenants that the controller reads at one time, from 1 to 64. It is the bound of the load that these reads give to the gateway and its database. A larger value does not help if the gateway has no free CPU.
- `defaultQuota` and `refuseUnknown` need `apps.claimCheck.issuer` and `apps.claimCheck.tenantClaim`. The chart refuses them without these values.

## The gateway customer

The quota for each period is in the gateway. The gateway uses the customer ID `<namespace>/<label>` and gets these values from the `TenantQuota`:

| Gateway value | Source |
|---|---|
| The budget of the period | `spend`. With no value, the customer has no spend limit. |
| The length of the period | `period`. A period of an hour starts at the full hour. A period of a day starts at 00:00 UTC. |
| The model calls for each minute | `rateLimit.requestsPerSecond` times 60. With no value, the customer has no rate. |

- For each model call with a verified tenant token, the egress proxy sets the customer ID from the namespace of the App pod and the tenant label in the token. Then the gateway counts the call for the customer. See "The tenant token".
- With `apps.claimCheck.tenantToken=false`, the app sends the customer ID as the `user` field of each model call. Use the App namespace and the label from `Koodam-Tenant` to form the ID. The gateway trusts the ID from the app and counts the call for that customer.
- The gateway refuses a model call of a customer at its budget with the error type `budget_exceeded`. This is the refusal `TenantQuotaExceeded` of the gateway. It refuses a call above the rate with the status 429.
- The spend is the count of the gateway for the current period. The request count comes from the successful model calls for the customer ID in the spend log since the start of the period.
- The gateway stops the count of the spend log at a maximum (`SPEND_LOGS_PAGINATION_COUNT_CAP` in LiteLLM), and then it sets the flag `total_is_capped`. The client gives this flag with the count. A count with the flag is a minimum, not an exact count.
- Each customer has one managed budget. Its ID starts with `kd-tenant-` and ends with a hash of the customer ID. A customer that already exists keeps its spend when it gets this budget.
- The controller reads the spend of all customers in one call, `/customer/list`, which is at most 10 seconds old. It counts the requests with one call for each customer. After a write to a customer, or if the list fails, it reads that customer alone.
- The customer ID is in the URL of 2 read calls to the gateway, so it can appear in the gateway access log. Use an opaque ID for the label and for the namespace ([records.md](records.md#use-opaque-ids)). With [protected records](protected-records.md), the bundled gateway writes no access log.

## The controller

The TenantQuota controller runs with `apps.enabled`. For each `TenantQuota` it does these steps:

1. It adds the finalizer `core.koodam.dev/tenantquota-customer`.
2. It makes the gateway customer for the namespace and tenant label with the limits of the spec. After a change of the spec, it sets the limits again.
3. Each 30 seconds, it reads the spend and the requests of the current period from the gateway and writes them to the status. The manager flag `--tenant-usage-interval` changes this time. It reads at most `tenants.usageWorkers` tenants at one time (`--tenant-usage-workers`). The controller writes the status only if a value changed.
4. It sets the condition `QuotaExceeded`. The status is `True` with the reason `TenantQuotaExceeded` when the requests or the spend are at the limit of the spec or above it. A new period of the gateway sets it back to `False` with the reason `WithinQuota`.
5. If the gateway stopped the count of the requests at its maximum, and this count is below `spec.requests`, the status is `Unknown` with the reason `RequestCountCapped`. The `requests` of the status are then a minimum. A spend at its limit still gives `True`.

- Each change of `QuotaExceeded` goes to the log of the manager, with the typed reason, the tenant label, the requests and the spend. In the namespace of an App with [protected records](protected-records.md#the-manager-log), the line has no tenant label.
- The condition `Ready` is `False` with the reason `GatewayError` while a gateway call fails. The message is fixed text. `QuotaExceeded` then keeps its last value.
- If 2 or more `TenantQuota` objects in one namespace use the same label, only the oldest one has an effect. Each other one has `Ready=False` with the reason `DuplicateTenant` and no use in its status. When the oldest one goes, the next one in the namespace gets the label, and the customer keeps its spend.
- A `TenantQuota` with the reserved label `koodam-no-tenant` has no effect. The API refuses a new one. For an object that is older than this rule, the controller sets `Ready=False` with the reason `ReservedTenant`. It makes no gateway call for the object, and a delete of the object does not delete the gateway customer. See "The tenant token".
- When you delete the last `TenantQuota` for a label in a namespace, the controller deletes the gateway customer and its budget before it removes the finalizer. While the gateway does not answer, the `TenantQuota` stays.

## Tenant load test

Use the `tenant-load` end-to-end spec on an isolated kind cluster that exists. The spec installs Koodam and the bundled gateway, uses the mock model, and removes its objects. It needs no provider key. Set `CLUSTER` to its kind cluster name and select its matching kube context. Set `RESULTS` to a new output directory that exists. Do not use an install with other workloads.

```sh
test "$(kubectl config current-context)" = "kind-$CLUSTER" && \
  KOODAM_TENANT_LOAD=1 KOODAM_E2E_RESULTS="$RESULTS" KIND_CLUSTER="$CLUSTER" \
  go test -count=1 -tags=e2e ./test/e2e/ -v -ginkgo.v -ginkgo.label-filter=tenant-load -timeout=3h
```

The spec has a small case for CI. The opt-in cases have 100, 1,000 and 2,000 tenants. Each case starts one AppVersion with two App pods and two claim check pods. It uses the default 30-second `tenants.usageInterval` and enables `tenants.refuseUnknown`. It limits the LiteLLM pod to one CPU and 2 GiB of memory, and the database pod to one CPU and 1 GiB. The controller and check pods have the limits of the chart and the controller.

The workload uses 20 concurrent model-request workers. Each tenant gets one request with a signed claim and the correct answer from the mock model. Five tenants have a request quota of one. A probe of each check pod for each of these tenants starts after its model answer. The probe uses a path that makes no model call. After the controller counts each first call and the probes observe the typed refusals, a second concurrent wave must return `TenantQuotaExceeded` for those five tenants and the mock answer for each other tenant. The small CI case has eight tenants and a quota of one for two tenants. A wrong model answer, an unexpected refusal, a missed usage record or a missing read in the gateway log fails the test. The count of model calls in the gateway log must equal the count of accepted requests of both waves.

The result file records the source commit, cluster capacity, image IDs, the workload, the number of ready quotas and the limits file size. It gives the time from the start of the measurement to a successful read of each tenant in the gateway log, plus the time from the first to the last such read. Compare these times with `tenants.usageInterval`. It also gives the HTTP status counts of those reads, database transaction and block counters before and after the workload, CPU counter differences, and the maximum sampled memory working set of the manager, gateway, database and each check pod. It records each attempt, including timeouts and missing answers, with fixed result categories. The delay of a refusal is measured from the model answer of the tenant to the first typed refusal at that check pod. This measures the result of the controller, kubelet, file reload and probe interval together.

The test limits its gateway log read and samples kubelet resources every five seconds. The sampled maximum can miss a peak between samples. The database counters cover all calls during the measurement. An incomplete result or missing source is a failed measurement. The test does not change production settings. [The small CI run](results/tenant-load-ci-8-attempt-2.json) records a complete workload and a later gateway connection failure in the suite.

### The tested count of tenants

[The record of 2026-12-30](results/tenant-load-2026-12-30.json) has one run of each large case at commit `8fcf6a8`, on one kind node with 8 CPU cores and 30 GiB of memory, with the limits and the settings above.

| Tenants | Read of the use of all tenants | From the model answer to the refusal in each check pod | Limits file | Maximum sampled memory: controller, check pod |
|---:|---:|---:|---:|---:|
| 100 | 18.8 s | 75 s | 1.7 kB | 26 MB, 9 MB |
| 1,000 | 161.8 s | 135 s to 155 s | 17 kB | 44 MB, 10 MB |
| 2,000 | 584.4 s | 125 s to 145 s | 34 kB | 69 MB, 10 MB |

In each case, each tenant got its correct answers, each limited tenant got its refusals, the other tenants got no refusal, and the gateway gave no HTTP error.

- **The tested count with the default settings is 100 tenants.** At this count, the controller reads the use of each tenant in less than one `tenants.usageInterval`. Keep the default of 30 seconds.
- **With 1,000 tenants or more, the use is late.** One read of all tenants takes longer than the interval. The use in the status can be some minutes old, and a `requests` limit can permit more calls for that time. A shorter interval does not correct this. Set a `rateLimit` or a `spend` limit together with `requests`, because these two do not wait for this read. [#713](https://github.com/mohanraj00/koodam/issues/713) has the cause.
- **The size of the limits file is not the first limit.** At 2,000 tenants with no rate limit, the file uses 3% of the maximum of a ConfigMap.

## Upgrade from v0.6.0

The controller creates customers with the new namespace IDs and leaves the old records in the gateway. New customers start the current period with zero spend and zero requests.

After the upgrade, use the gateway customer delete call with the old ID (the raw tenant label) to remove each old customer. If an old label contains a slash, compare it with the current customer IDs first. Do not delete an ID that is the same as a current customer ID. The gateway can keep the earlier use of that customer.

## The spend report

```sh
koodam usage --by tenant -n shop
```

The command shows 1 line for each `TenantQuota` of the namespace that is `Ready`: the tenant label, the App, the requests and the spend of the current period, the mark `EXCEEDED` and the end of the period. It reads the status of the `TenantQuota` objects, so it shows only the tenants of that namespace. [cli.md](cli.md) has the columns.

The use of a tenant includes its model calls through each App in the namespace, also for a `TenantQuota` with an `appRef`.

## The limits of a caller

State: in `main` ([#666](https://github.com/mohanraj00/koodam/issues/666)). No release has this function. It is off by default.

A caller is the caller label of the signed claim (`apps.claimCheck.callerClaim`). A `TenantQuota` can give each caller of its tenant the same limits. Thus one caller cannot use the full quota of the tenant.

```yaml
spec:
  tenant: branch-north
  period: Day
  spend: "5"
  callers:
    requests: 200
    spend: "0.20"
    rateLimit:
      requestsPerSecond: "1"
      burst: 5
```

| Field | Rule |
|---|---|
| `callers.requests` | Optional. The maximum count of model calls of one caller in one period of the tenant. |
| `callers.spend` | Optional. The maximum spend of one caller in one period of the tenant. |
| `callers.rateLimit` | Optional. The rate limit of one caller, with the same fields and the same division between the check pods as `rateLimit`. |

- `callers: {}` sets no limit, and counts the use of each caller.
- With no `callers`, Koodam keeps no record of a caller, and the model calls stay as they are.
- The limits of the tenant stay. Each call counts for the caller and for the tenant.
- There is no object for one caller. Each caller of a tenant has the same limits.

To use `callers`, set the chart value `tenants.callerLimits` to `true`. It adds the hook to the gateway, and it lets the claim check and the egress proxy send the caller label. It needs the bundled gateway, the egress proxy, `apps.claimCheck.tenantClaim` and the tenant token, and the chart refuses an install without them. If a `TenantQuota` has `callers` and the value is `false`, `Ready` is `False` with the reason `CallersNotAvailable`, and the message names the missing part.

### The path of a call

1. The claim check puts the caller label in the signed tenant token, together with the tenant label. It does this only if the install has the hook of step 3. An egress proxy of an old version refuses a token with a caller label.
2. The egress proxy examines the token. It removes the header `Koodam-Caller` of the pod, and it sets this header from the token. Thus the code in the pod cannot select the caller. The proxy sets the header only if the gateway has the hook of step 3.
3. A hook of the gateway reads the header and removes it before the gateway makes its own records. It refuses a caller at its limit.
4. After a model call that succeeds, the hook adds 1 request and the cost of the call to the record of the caller.

### The refusals

| Reason | Status | Who refuses |
|---|---|---|
| `CallerRateLimited` | `429` | The claim check. The token bucket of the caller is empty. `Retry-After` gives the seconds until the next token. |
| `CallerQuotaExceeded` | `429` | The gateway refuses a model call of a caller at its limit. The claim check refuses each request of this caller after it reads the mark from the limits file. |
| `CallerMissing` | `403` | The gateway. The tenant has `callers`, and the model call has no caller label. An old token of the time before the upgrade gives this refusal until it expires. A label that cannot be the value of a header also gives this refusal: use only visible ASCII characters in the caller claim. |
| `CallerCallsOpen` | `429` | The gateway. The tenant has 1000 model calls with no result. This limit protects the memory of the gateway. A cancelled call can count for a maximum of one hour. |
| `CallerUseNotAvailable` | `503` | The gateway. The hook cannot read the limits or the record of the caller from the database. It makes no model call. |

The claim check examines the caller first, and then the tenant. A request that the caller limit refuses uses no token of the tenant.

### The record of a caller

The record has the customer ID of the tenant, the caller label, the end of the period, the count of the requests and the spend. It has no model input, no model name and no time of a call. It is in its own schema `koodam` in the gateway database. The records that the gateway makes for each call have no caller label.

- The record is for the current period only. The hook deletes the records of an old period in the first minutes of the next period. If the gateway is down at that time, it deletes them after it starts, at the first read of the controller.
- The controller reads the records at each `tenants.usageInterval`. It writes the callers with the highest spend to `status.callers`, with a maximum of 500, and the number of all callers to `status.callerCount`. An entry has `exceeded: true` if the caller is at a limit. At the first read after the end of a period, it removes the callers of that period from the status and from the limits file.
- The totals of the tenant stay as they are now.
- Select a claim with a random value for `apps.claimCheck.callerClaim`. Do not use an email address or a name.

`koodam usage --by caller -n shop` shows the tenant, the caller, the requests and the spend of the current period from `status.callers`.

### The limits of accuracy

- The gateway examines the limit before a call and adds the cost after it. Calls that run at the same time can thus go above the limit by the cost of these calls.
- The claim check gets the mark at the same speed as the mark of a tenant. Until then, a request of a caller at its limit gets to the App, and its model calls get the refusal from the gateway.
- An App can use the token of one caller for a model call of a different caller until the token expires. It cannot use the label of a caller that sent no request in that time.
- Koodam does not delete a caller label from a database backup, from the audit log or the etcd history of Kubernetes, or from the App ingress spans, which have the caller label of each request. Set the retention of these places to agree with your own rule. In the audit policy of Kubernetes, record `TenantQuota` and the ConfigMaps of the check namespace at the level `Metadata`. Then the audit log has no status and no limits file, and thus no caller label.

## How exact the limits are

Koodam has no count that all the pods share before each request. A limit that comes from the state of one pod, or from a read at an interval, is thus not exact. A tenant can get more than a limit in these cases:

| Limit | Cause | Effect |
|---|---|---|
| `requests` | Koodam sends no limit of the request count to the gateway. The controller reads the count from the gateway at each `tenants.usageInterval`. Then the mark of the condition `QuotaExceeded` goes to the pods in the limits file. | The claim check accepts the requests of the tenant until each pod has the mark. With no `rateLimit` and no `spend`, nothing limits the count of these requests. |
| `rateLimit.requestsPerSecond` | The pods do not read a new limits file at the same time. | After a new version gets a weight or a version gets more replicas, a tenant can get more than its rate until each pod reads the new file. |
| `rateLimit.burst` | Each pod has its own token bucket. | A tenant can get one request from each pod at one time. |

- Set a `rateLimit` or a `spend` limit together with `requests`. The rate then limits the requests in the time before the mark. The `spend` limit does not use the mark: the gateway refuses a model call of a customer at its budget.
- The rate and the burst of `tenants.defaultQuota` have the same 2 causes as the rate and the burst of a `TenantQuota`.
- [#429](https://github.com/mohanraj00/koodam/issues/429) has the work for a request limit at one shared point. [#428](https://github.com/mohanraj00/koodam/issues/428) has the work for a rate and a burst that the pods share.

## The tenant token

The code in an App pod is not trusted. Thus the gateway must not count a model call for a tenant label that this code selects. With a tenant claim (`apps.claimCheck.tenantClaim`), the tenant token binds each model call of an App pod to the tenant of a request. The chart value `apps.claimCheck.tenantToken` sets it, and the default is `true`.

1. The controller makes an Ed25519 key for each AppVersion. The private seed is in the Secret `kd-<UID of the AppVersion>` in the check namespace, and only the check pods mount it. The public key is in `status.tenantTokenKey` of the AppVersion.
2. For each request with a tenant label, the claim check signs a token with the label and an end time. The app container gets the token in the header `Koodam-Tenant-Token`. The token has a life of 10 minutes from the start of the request.
3. The app sends the header `Koodam-Tenant-Token` with each model call.
4. The egress proxy reads the public key from the status of the AppVersion of the pod. It examines the signature and the end time of the token.
5. For a valid token, the proxy sets the header `x-litellm-customer-id` to `<namespace>/<label>`. The proxy gets the namespace from the identified App pod and the label from the verified token. It removes the customer headers that the pod sent. The gateway reads this header before each field of the body, so a `user` field of the app has no effect on the count.

If the token is not valid, the app gets the status `403` from the proxy. The header `Koodam-Reason` and the egress span have the typed reason:

| Reason | Meaning |
|---|---|
| `TenantTokenMissing` | The model call has no tenant token. |
| `TenantTokenInvalid` | The token is not a token of the AppVersion of the pod: it has a false signature, or it is not a token. |
| `TenantTokenExpired` | The token is at its end time or after it. |
| `TenantTokenNoKey` | The status of the AppVersion has no key. The controller writes the key before it makes the pods. |
| `TenantLabelNotASCII` | The tenant label cannot be the value of a header. |
| `AppKeyOutOfPod` | The model call has the gateway key of an AppVersion, and the pod is not a pod of that AppVersion. |
| `KeyScanLimit` | The model call has more key texts than the proxy examines, or its headers, its query and its path are together too long, or a query value has an escape that is not valid. |

- An app can make a model call only for a request with a tenant label. A model call with no request of a tenant gets the refusal `TenantTokenMissing`.
- A tenant label must have only visible ASCII characters, with no space at its start or end.
- Each model call of an Agent pod or a Workspace pod gets the reserved customer `koodam-no-tenant`. Thus the code in these pods cannot make the gateway count a call for a tenant.
- No tenant can have the label `koodam-no-tenant`. The claim check refuses a claim with this label (`ReservedTenant`), the egress proxy refuses a token with it, the API refuses a `TenantQuota` with it, and the gateway client makes no customer limits for it. Limits on this customer would stop the model calls of each Agent and each Workspace.
- The proxy refuses the gateway key of an AppVersion in a model call of a different pod (`AppKeyOutOfPod`). An App pod can send its key to an Agent pod or a Workspace pod. Without this check, that pod can make a model call with the key of the App and with no tenant.
  - The proxy reads the hash of the key from the status of the AppVersion, and it makes the hash of each key text in the call.
  - It examines each header value, each query value and the path of the call. These include `Authorization`, `x-litellm-api-key`, `API-Key`, `x-api-key`, `x-goog-api-key`, `Ocp-Apim-Subscription-Key`, `litellm_user_api_key`, `Sec-WebSocket-Protocol` and the query value `key`.
  - It examines each value in the forms that the gateway reads: with no change, with a word (`Bearer`, `bearer` or `Basic`) removed at each position, and as base64 text. For base64 text, it uses the 2 behaviors that the Python decoder of a gateway can have for a pad character.
  - The scan of one call has 2 limits, so a call with much text cannot use much memory or time of the proxy. One limit is for the number of key texts. The other limit is for the total length of the headers, the query and the path. A call of a client has one short key. The proxy refuses a call over a limit (`KeyScanLimit`), because a key can be in the part that it did not examine. It also refuses a call with a query value that has an escape that is not valid.
- The egress proxy removes the header `Koodam-Caller` of the pod from each model call.
- The gateway does not get the token, and no span has the token or the tenant label.

With a tenant claim, the app must send the header `Koodam-Tenant-Token` with each model call. To turn this off, set `apps.claimCheck.tenantToken=false`.

The tenant token has these limits:

- An app can use the token of a tenant for a model call of a different request, until the end time of the token. It cannot use the label of a tenant that sent no request to it in that time.
- A principal that can create pods or read Secrets in the namespace of the App can read the seed. It can then sign a token for each tenant label in that namespace.
- The proxy finds the pod of a call from the source IP and the pod labels. A principal that can change the labels of a pod can change the identity of the pod.
- The proxy must be on the path of each model call. A gateway of the mode `existing` at a public address, or an `extraEgress` rule that opens the gateway, lets a pod call the gateway directly. The gateway then trusts the label that the pod sends.
- The key check of the proxy is defense in depth. It is not a full bind of the key to the pod:
  - A pod that calls the gateway directly, as in the limit before this one, can use the key of an App.
  - The check finds a key in the locations and the forms that the gateway version of the chart reads. A different gateway version or a different gateway configuration can read a key from a different location.
  - An app can make a model call for a different pod. Such a call needs a tenant token, so the gateway counts it for a tenant that sent a request in the life of the token.
- After the loss of the Secret of the seed, the version gets a new key and new pods. The proxy refuses the model calls of the old pods with `TenantTokenInvalid` until they stop.

## Errors

| Condition and reason | Meaning |
|---|---|
| `Ready=False`, `DuplicateTenant` | An older `TenantQuota` in the same namespace has the same tenant label. |
| `Ready=False`, `ReservedTenant` | The tenant is `koodam-no-tenant`. |
| `Ready=False`, `GatewayError` | A call to the gateway failed. The controller tries again. |
| `Ready=False`, `CallersNotAvailable` | The spec has `callers`, and a part that the limits of a caller need is missing. The message names the part. The limits of the tenant have effect. |
| `QuotaExceeded=True`, `TenantQuotaExceeded` | The tenant is at a limit of the current period. |
| `QuotaExceeded=Unknown`, `RequestCountCapped` | The gateway stopped the count below the limit. |

The claim check refuses a request with status 401 if the claim is missing or not valid, 403 for an unknown or a reserved tenant, and 429 for `TenantRateLimited` or `TenantQuotaExceeded`. [The refusals of the claim check](#the-refusals-of-the-claim-check) has each reason.
