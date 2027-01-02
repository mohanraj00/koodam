# Protected records of an App

Release: not in a release yet.

The logs of Koodam can have a label that identifies a person or a client: the caller and the tenant of a claim, the address of a pod, or the host of a call. The protected record is an option of the operator for selected [Apps](apps.md). The claim check, the egress proxy and the manager then write only the fields that this page permits. A part does not write an identifying field and remove it later: the field never goes to the log.

**The option does not change the gateway.** The access log, the error log, the guard lines and the database of the gateway can still have the tenant label and data of a call. Keep these logs away from a log store until the gateway has its own option.

The option is off by default. With an empty list, each record and each pod template stays the same.

## Turn it on

Name each App as `namespace/name`:

```yaml
apps:
  enabled: true
  protectedRecords:
  - dev/shop
```

The list has an effect only with `apps.enabled`. The chart gives the list to the manager and to the egress proxy. The manager and the egress proxy do not start with an item that is not `namespace/name`.

A change of the list has these effects:

- The manager and the egress proxy start again. The gateway does not.
- The check pods of each App that you add or remove are replaced. The pods of the App stay.
- The logs from before the change keep their lines. Delete them in your log store if it is necessary.

If you install with no chart, set `--protected-apps=dev/shop` on the manager and on the egress proxy.

## Who selects the record

Only the operator selects the record, with the list. The selection uses these names:

| Part | The source of the name |
|---|---|
| The claim check | The flag `--protected-records`, which the controller sets on the check pods of the App. |
| The egress proxy | The App label of the pod with the source IP of the call, which the [App identity](egress-spans.md#app-pods-183) uses. |
| The manager | The namespace of the `TenantQuota`. |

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

## The restricted quota records

The gateway must know the tenant to count its quota. Thus these records keep the tenant label, and the gateway logs can have it too. They are restricted data, not diagnostic records. Do not send them to a log store, a dashboard or an alert.

| Record | Location | The identifying data |
|---|---|---|
| The access log and the error log of the gateway | The output of the gateway pod | The customer ID in a query, the address of a client, and the text of an error. |
| The guard line of a block | The output of the gateway pod | The digest of a text, and the model name of the request. |
| The record of a failed model call | The database of the gateway | The text of the error, and the data of the next list. |
| The gateway customer and its daily totals | The database of the gateway | The customer ID, `<namespace>/<tenant>`. |
| The spend record of a model call that succeeded | The database of the gateway | The customer ID, and the data of the next list. |
| `TenantQuota` | The Kubernetes API | The tenant label, in the spec and possibly in the name. With `spec.callers`, the status also has the [caller labels](tenants.md#the-record-of-a-caller) of the current period. |
| The [limits file](tenants.md#the-limits-file) | A ConfigMap in the namespace of the check pods | The tenant labels. |
| The [record of a caller](tenants.md#the-record-of-a-caller) | The table `koodam.caller_use` in the database of the gateway | The customer ID and the caller label. |
| The [spend report](tenants.md#the-spend-report) | The output of `koodam usage --by tenant` | The tenant labels. |

A spend record also has data that the App sends with the model call:

- the address of the client of the gateway, which is the egress proxy if the gateway does not trust a forwarded address;
- the `User-Agent` header;
- the value of `x-litellm-trace-id` as the session;
- the tags in `x-litellm-tags`. The daily totals have them too, and the `User-Agent` header becomes a tag.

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
| Manager | text lines, no contract | fewer fields | A query on `tenant` or `name` finds no line of the namespace. |
| Gateway log and guard lines | no contract for the log, `v` 1 for the guard | the same | None. |
| App ingress metrics and the example alerts | no promise | the same | None. |
| An exporter of traces | Koodam has none | none | When an exporter exists, it must get the protected record, not the default one. |

The option needs the manager, the claim check and the egress proxy of the same Koodam release. A release before this option has no flag and no value for it.

A failed write of a span has no effect on the call, with each record.

## What this does not cover

- **The logs of the App.** Koodam does not change the output or the traces of your containers.
- **Parts that Koodam does not install.** Examples are the access log of the HTTP gateway in front of the App, a service mesh, the network flow logs and the log of a model provider.
- **The gateway, bundled or your own.** The manager sends the customer ID in a query to the gateway, and the gateway can log it.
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
| Chart | `test/chart/protected_test.go` | The rendered objects |

No test runs all parts together in a cluster. No test has a trace collector, because Koodam has no exporter.
