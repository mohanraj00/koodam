# Protected records of an App

Release: not in a release yet.

The logs of Koodam can have a label that identifies a person or a client: the caller and the tenant of a claim, the address of a pod, or the host of a call. The protected record is an option of the operator for selected [Apps](apps.md). Each part of Koodam then writes only the fields that this page permits. A part does not write an identifying field and remove it later: the field never goes to the log.

The option is off by default. With an empty list, each record and each pod template stays the same.

## Turn it on

Name each App as `namespace/name`:

```yaml
apps:
  enabled: true
  protectedRecords:
  - dev/shop
```

The list has an effect only with `apps.enabled`. The chart gives the list to the manager, to the egress proxy and to the bundled gateway. The manager and the egress proxy do not start with an item that is not `namespace/name`.

A change of the list has these effects:

- The manager, the egress proxy and the bundled gateway start again. A model call fails while the gateway starts.
- The check pods of each App that you add or remove are replaced. The pods of the App stay.
- The database pod of the gateway does not change.
- Kubernetes replaces the pods one after the other. Until the last old pod of the manager, of the egress proxy and of the check stops, an old pod can write the default record, with the identifying fields.
- The logs from before the end of the change keep their lines.

Thus the change has no effect on a record of an old pod. To have no default record of an App, add the App to the list before you create it, and wait until the new pods of the manager and of the egress proxy are ready and the old pods are gone. For an App that runs already, wait until the old pods are gone, then delete the older lines in your log store if it is necessary.

If you install with no chart, set `--protected-apps=dev/shop` on the manager and on the egress proxy. Then the sections about the bundled gateway do not apply.

## Who selects the record

Only the operator selects the record, with the list. The selection uses these names:

| Part | The source of the name |
|---|---|
| The claim check | The flag `--protected-records`, which the controller sets on the check pods of the App. |
| The egress proxy | The App label of the pod with the source IP of the call, which the [App identity](egress-spans.md#app-pods-183) uses. |
| The manager | The namespace of the `TenantQuota`. |
| The gateway guard | The metadata of the gateway key, which the controller sets. |

A claim, a header, a query, a body or a model request has no effect on the selection. A person who can change the pod labels in the namespace of the App can change the identity of a pod. Do not give that permission to a user of the App.

## The permitted fields

A field that is not in these tables is not in a protected record.

### The App ingress span

The [App ingress span](app-ingress-spans.md) keeps `v` 1. It has no `caller` and no `tenant`, which are optional fields of the contract. It has one more field, `profile`.

| Field | Value |
|---|---|
| `v`, `kind`, `profile` | `1`, `app-ingress` and `protected`. |
| `app`, `version`, `zone` | Names that the operator gives. |
| `method` | A method of the fixed set, or `OTHER`. |
| `status` | The HTTP status. |
| `outcome` | A word of the fixed set in [Outcomes](app-ingress-spans.md#outcomes). |
| `time`, `durationMs` | The start and the time of the request. |

The App still gets the caller and the tenant in its headers. The protected record does not change what the App receives.

The check also writes no error of its HTTP server, because such an error can have the address of the sender.

The [App ingress metrics](metrics.md#app-ingress-metrics) have no caller and no tenant, with each configuration.

### The egress span

The protected egress span has `v` 3, because it has no `source`. A reader of [version 2](egress-spans.md), for example `koodam trace`, skips it.

| Field | Value |
|---|---|
| `v`, `profile` | `3` and `protected`. |
| `kind`, `method`, `result` | A word of the fixed sets of the egress span contract. |
| `reason` | A reason of the egress span contract. It is not in a `control` span, because there it is text of a person. |
| `path` | A known gateway route, or `/llm/`. |
| `status` | The HTTP status. |
| `bytesIn`, `bytesOut` | The bytes of the call. |
| `time`, `durationMs` | The start and the time of the call. |
| `namespace`, `app`, `appVersion`, `zone` | Names that the operator gives. |

The record has no `source`, `host`, `sni`, `port`, `pod`, `user`, `run`, `runID`, `claimed` or `by`.

The proxy uses this record for:

- a call of a pod of a protected App;
- a record that names the namespace of a protected App, and no App, Agent or Workspace, for example a connection limit;
- a record with no identity and no namespace, because the call can come from a protected App.

A call of a different App, an Agent or a Workspace keeps its version 2 span, also in the same namespace.

With a list, the proxy writes no error of its HTTP servers, because such an error can have the address of a pod.

To read the protected spans, use the log of the proxy pods:

```sh
kubectl -n koodam-system logs -l app.kubernetes.io/component=egress-proxy --tail=-1 | grep '"profile":"protected"'
```

### The manager log

A tenant belongs to a namespace, not to one App. Thus the rule applies to each `TenantQuota` in the namespace of a protected App, also if a different App of the namespace uses the tenant.

- A line about a `TenantQuota` has the controller, the namespace, the reason, the requests and the spend. It has no tenant label and no name of the `TenantQuota`, because the name can be the label.
- An error of the Kubernetes API for a `TenantQuota` has only the reason of the API, for example `Conflict`.

Use `kubectl get tenantquotas -n dev` to find the object of a line.

### The bundled gateway

**One App in the list turns off the access log and the error log of the bundled gateway for all its callers.** All Apps, Agents and Workspaces use one gateway, so this applies also to those that are not in the list. The egress record keeps the status and the reason of each call. If you need the gateway logs of other callers, run a separate gateway for them, in a second install of Koodam.

These items apply to the full gateway when the list has an App:

- The gateway writes no access line, because the line has an address and a query. The manager reads a customer with its ID in the query.
- The loggers of the gateway write no error line, because the text can have a customer ID, a model name of the request or an error of the provider. The gateway still writes its start text.
- The gateway makes no database record of a failed call.
- The database does not log an error of a statement of the gateway, because the text can have a customer ID.

To find a failed model call, use the status and the reason of the egress span. To get the gateway log for an analysis, remove the list for a short time. Then the default lines come back for all callers.

Do not set `JSON_LOGS` or `LITELLM_LOG` with `gateway.bundled.litellm.extraEnvFromSecrets`. These variables can change the loggers of the gateway.

The [guard](gateway-guard.md) is optional. Its line for a key of a protected App has `v` 2 and the `profile` `protected`. It has no `digest` and no `model`. A person can compare the digest of a short text with the digest of a guess, and the model name is text of the request. The guard lines of all other keys stay at version 1.

The [zone hook](zones.md) writes only the zone and a model name of the chart values. It does not change.

## The restricted quota records

The gateway must know the tenant to count its quota. Thus these records keep the tenant label. They are restricted data, not diagnostic records. Do not send them to a log store, a dashboard or an alert.

| Record | Location | The identifying data |
|---|---|---|
| The gateway customer and its daily totals | The database of the gateway | The customer ID, `<namespace>/<tenant>`. |
| The spend record of a model call that succeeded | The database of the gateway | The customer ID, and the data of the next list. |
| `TenantQuota` | The Kubernetes API | The tenant label, in the spec and possibly in the name. With `spec.callers`, the status also has the [caller labels](tenants.md#the-record-of-a-caller) of the current period. |
| The [limits file](tenants.md#the-limits-file) | A ConfigMap in the namespace of the check pods | The tenant labels, and the label of each caller at its limit. |
| The [record of a caller](tenants.md#the-record-of-a-caller) | The table `koodam.caller_use` in the database of the gateway | The customer ID and the caller label. |
| The [spend report](tenants.md#the-spend-report) | The output of `koodam usage --by tenant` and `koodam usage --by caller` | The tenant labels and the caller labels. |

A spend record also has data that the App sends with the model call:

- the address of the client of the gateway, which is the egress proxy if the gateway does not trust a forwarded address;
- the `User-Agent` header;
- the value of `x-litellm-trace-id` as the session;
- the tags in `x-litellm-tags`. The daily totals have them too. The `User-Agent` header does not become a tag.

Koodam does not remove this data. Do not put an identifier in these headers in the App.

Give access to these records only to the operator:

- Keep the NetworkPolicy of the gateway and of its database on ([gateway.md](gateway.md#the-network-access-to-the-bundled-gateway)).
- Give `get` and `list` on `tenantquotas` only to the people who set the quotas.
- Give no user access to the namespace of the check pods.

## Compatibility

| Component | Default record | Record with the option | Effect on a reader |
|---|---|---|---|
| Claim check | `v` 1 | `v` 1, `profile`, no labels | A reader of version 1 reads it. A report for each caller or tenant is empty. |
| Egress proxy | `v` 2 | `v` 3 | A reader of version 2 skips it. `koodam trace app/shop` shows no call of the App. |
| Gateway guard | `v` 1 | `v` 2 | A reader that needs `digest` must skip it. |
| Gateway zone hook | no `v` | the same | None. |
| Manager | text lines, no contract | fewer fields | A query on `tenant` or `name` finds no line of the namespace. |
| Gateway log, external or bundled | no contract | bundled: start text only. External: no change | A parser of the access log gets no line. |
| App ingress metrics and the example alerts | no promise | the same | None. |
| An exporter of traces | Koodam has none | none | When an exporter exists, it must get the protected record, not the default one. |

The option needs the manager, the claim check and the egress proxy of the same Koodam release. A release before this option has no flag and no value for it. The gateway part needs the LiteLLM version that the chart pins. If you set a different image, do the check below again.

A failed write of a span has no effect on the call, with each record.

## What this does not cover

- **The logs of the App.** Koodam does not change the output or the traces of your containers.
- **Parts that Koodam does not install.** Examples are the access log of the HTTP gateway in front of the App, a service mesh, the network flow logs and the log of a model provider.
- **A gateway that you install** (`gateway.mode: existing`). The manager sends the customer ID in a query to this gateway. Turn off its access log and its error details yourself.
- **The audit log of the Kubernetes API.** It can have the name and the spec of a `TenantQuota`.
- **Agents and Workspaces.** Their spans keep each field.
- **The names that the operator gives.** Do not put an identifier in the name of an App, a version or a namespace.
- **Time and size.** A record keeps its time, its duration and its byte counts. A person with 2 logs can use them to join 2 records.
- **An App that is alone with one client.** Each record of such an App is a record of that client.

## How it is tested

Each test puts a different marker in each field that a caller, a pod or a provider controls. Then it searches the records.

| Part | Test | The sink |
|---|---|---|
| Claim check | `internal/appclaim/protected_test.go`: an accepted call, a refused tenant, a refused issuer and a malformed token | The span writer and the metrics page |
| Egress proxy | `internal/egress/protected_test.go`: an accepted call, a refused port and a call with no identity, with a sink that works and a sink that fails | The span writer |
| Manager | `internal/controller/protected_test.go`: a new quota state, a delete, a gateway error and an API error | The logger |
| Guard | `tests/test_guard_hook.py` | The standard output |
| Chart | `test/chart/protected_test.go` | The rendered objects |
| Gateway and its database | `hack/protected-gateway-check/check.py` | The container logs and the spend records |

The gateway check is not a part of CI. It needs docker and helm, and it starts the gateway image and the database image of the chart. It sends the calls with no protected App first, and it fails if the search then finds no marker. Run it after each change of the gateway image:

```sh
python3 -B hack/protected-gateway-check/check.py
```

The kind test `test/e2e/records_test.go` runs all parts together in a cluster. It adds an App to the list and then sends these calls:

- a call that succeeds;
- a call of a tenant at its quota;
- a call with a wrong signature, and a call with a malformed token;
- a model call that the gateway refuses;
- a call to a host that the egress proxy cannot reach.

The calls have markers in the caller, the tenant, the body, the path, the query, the sender address, the trace ID, the baggage, the host and the model name. The test then searches each record of [records.md](records.md). Only the restricted quota records can have the tenant, and no record can have a different marker. The namespace is a name that the operator gives.

No test has a trace collector, because Koodam has no exporter.
