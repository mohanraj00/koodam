# Prometheus metrics

Release: v0.8.0.

The controller serves metrics at `/metrics`. Use the HTTPS endpoint with authentication and authorization for these
metrics. Set `--metrics-bind-address=:8443` to enable it. The default bind address is `0`, which disables the endpoint.

HTTP mode has no authentication and exposes spend and budget data for all namespaces to any client that can reach it.
Use HTTP only for local debugging. Set `--metrics-secure=false` and bind to `127.0.0.1`, for example with
`--metrics-bind-address=127.0.0.1:8080`.

Each scrape lists Agents in the manager cache with a 5-second time limit. The run and money metrics show the Agents
that exist at scrape time. When an Agent is deleted, its values leave the totals. For a replicated controller,
query one scrape target for the run and money metrics. If the list fails, the collector emits only the error counter.
The collector skips each sample it cannot create and increases the error counter by 1 for each skipped sample.

| Metric | Type | Labels | Example PromQL |
|---|---|---|---|
| `koodam_agent_runs` | Gauge | `namespace`, `phase` | `sum by (namespace) (koodam_agent_runs{phase="Failed"})` |
| `koodam_agent_run_duration_seconds` | Summary | `namespace`, `phase` | See the mean duration query below. |
| `koodam_agent_spend_usd` | Gauge | `namespace`, `model` | `sum by (namespace) (koodam_agent_spend_usd)` |
| `koodam_agent_budget_usd` | Gauge | `namespace`, `model` | `sum by (namespace) (koodam_agent_budget_usd)` |
| `koodam_metrics_scrape_errors_total` | Counter | None | `increase(koodam_metrics_scrape_errors_total[5m])` |
| `koodam_revoke_failures_total` | Counter | `kind` | `increase(koodam_revoke_failures_total[15m]) > 0` |

The duration summary uses `status.startedAt` and `status.completedAt` for `Succeeded` and `Failed` runs. Both times
must be set and the end time must be at or after the start time. The summary has a `_count` and a `_sum` in seconds.
They can decrease when an Agent is deleted. Query the current mean duration in seconds with this expression.

```promql
koodam_agent_run_duration_seconds_sum / koodam_agent_run_duration_seconds_count
```

Spend uses finite values from `status.usage.models` and labels each value with the model in that entry. If no entry
has a finite spend value, the collector uses finite `status.usage.spend` for `spec.model` or the first entry in
`spec.models`. Budget uses the declared `spec.budget` and labels it with `spec.model` or the first entry in
`spec.models`. The gateway price table must use USD for the metric names to match the currency.

The collector uses only the `namespace`, `phase` and `model` labels. An empty phase is `Pending`. Any phase outside
the Agent phase list is `Unknown`. The collector uses no key values, key hashes, key aliases, tokens, user names or
login values for labels.

## Revoke failures

`koodam_revoke_failures_total` counts each failed key block of a revoke. A revoke blocks the gateway key before
it deletes or reads anything. If the block fails, the controller keeps the key owner and tries the revoke again.
Thus a value that increases shows a key that can still make calls. The `kind` label is the kind of the key owner:
`Agent`, `AppVersion`, `TestKey` or `Workspace`. Each kind starts at 0, so `increase()` works before the first
failure. The counter is in the controller process, so a restart sets it to 0.

The counter has only the `kind` label. It uses no key value, key hash, key alias, token, user name or login value.

## ServiceMonitor

If your cluster has the Prometheus Operator, the chart can make a `ServiceMonitor` for the metrics Service. It is off
by default. Set these values:

```yaml
metrics:
  enabled: true
  serviceMonitor:
    enabled: true
    # Labels that your Prometheus uses to select a ServiceMonitor.
    labels:
      release: prometheus
    interval: 30s
```

The chart fails if `metrics.serviceMonitor.enabled` is true and `metrics.enabled` is false. The ServiceMonitor uses
HTTPS and the service account token of Prometheus. The chart endpoint uses a self-signed certificate, so the
ServiceMonitor skips the certificate check by default. If the controller has a certificate from a known CA, set the CA
and the server name in `metrics.serviceMonitor.tlsConfig`, so that Prometheus checks the certificate. Give the
controller the certificate with `--metrics-cert-path`.

The endpoint authorizes each scrape with a SubjectAccessReview. The chart gives Prometheus no RBAC. Bind the
Prometheus service account to a ClusterRole with this rule:

```yaml
rules:
- nonResourceURLs: ["/metrics"]
  verbs: ["get"]
```


## App ingress metrics

Each claim-check pod serves its own metrics on `127.0.0.1:15079/metrics`. The endpoint has no Service,
route or network ingress rule. To read it, use the Kubernetes API with authentication and authorization.
For example, select a check pod with the labels of the App and version, then open a local port forward.
The operator of the check namespace manages this access. Do not give App authors access to that namespace.

```sh
kubectl -n koodam-system-checks get pods -l koodam.dev/claim-app=catalogue
kubectl -n koodam-system-checks port-forward pod/<check-pod> 15079:15079
# From a different terminal on the same trusted host:
curl --fail http://127.0.0.1:15079/metrics
```

For monitoring, give each check replica its own local port and scrape target. The monitor must track pod
replacement and reconnect to new pods. Use an operator-managed identity with `get` and `list` on pods and
`create` on `pods/portforward` in the check namespace. Port-forward permission gives access to other ports
of those pods. Use it only for a trusted operator. Keep the monitor and its local ports private. For the
controller metrics, use the HTTPS configuration above.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `koodam_app_requests_total` | Counter | `namespace`, `app`, `version`, `status_class` | One request that ends at the check |
| `koodam_app_request_duration_seconds` | Histogram | `namespace`, `app`, `version`, `status_class` | Time in the check, including the App answer |
| `koodam_app_claim_decisions_total` | Counter | `namespace`, `app`, `version`, `reason` | One decision of the check |

The names come from the AppVersion, and each process serves one version only. The status class is `1xx`,
`2xx`, `3xx`, `4xx`, `5xx` or `unknown` (for example, an aborted answer). The decision reasons are `ok`,
`syntax`, `algorithm`, `key`, `signature`, `issuer`, `audience`, `time`, `caller`, `tenant`, `claim-missing`,
`claim-value`, `ZoneMismatch`, `UnknownTenant`, `ReservedTenant`, `TenantQuotaExceeded`,
`CallerQuotaExceeded`, `CallerRateLimited`,
`TenantRateLimited`, `anonymous`, `AppRateLimited`, `BodyTooLarge`, `AppBusy` and `unknown`. The histogram uses the Prometheus default buckets. These fixed sets and
one pod's AppVersion names are the only sources of metric labels. The check uses no caller, tenant,
request path, method, header, body, address or token as a metric label. All series start at zero and reset
on a check process restart. Use `increase` or `rate` on each replica before a sum across replicas.

The check can accept a claim (`reason="ok"`) and send an HTTP 500 from the App (`status_class="5xx"`).
An HTTP 200 does not show that the operation in the App gave the correct result. An external probe that
checks a synthetic result is necessary for that ([app-monitor.md](app-monitor.md)). The metrics cover requests that reach a check handler.
For example, a Gateway failure before a check gets a request has no sample in these metrics. When the
claim check is off, Koodam has no source for these request metrics.

### Example App alerts

[The example rules](../examples/app-alerts/rules.yml) are off by default. Install them in the Prometheus
of the operator. The first rule also needs kube-state-metrics with the Deployment label allowlist
`deployments=[koodam.dev/app]`. The Deployment status gives the count of Ready App pods. This example
counts the pods of all versions of an App, including versions with weight zero. Check the live route and
its weights if a Ready pod exists but the App does not answer. Missing Deployment samples, missing check
scrapes, and a window with no requests are unknown and require a separate monitor check.

The second rule is an example policy for a share of HTTP 5xx answers. Select the threshold and time window
for your App. The alert uses the HTTP answer, not the decision of the claim check. Verify the example with
`promtool test rules examples/app-alerts/rules.test.yml` from the repository root.

For `AppNoReadyPod`, start with `kubectl -n <namespace> get pods -l koodam.dev/app=<app>`. Read the pod events
and the Deployment status. For `AppHigh5xxShare`, start with `kubectl -n <namespace> get app <app> -o yaml`.
Read the endpoint weights and compare the per-version HTTP metrics and App health. For either alert, when
an earlier version still serves, use `kubectl -n <namespace> edit app <app>` and change the endpoint's
`spec.endpoints[].versions` weights to send the traffic to the earlier version. Read `status.endpoints`
to check the weights in effect. Check the operation again from a client before you close the incident.
