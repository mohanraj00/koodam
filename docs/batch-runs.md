# Batch runs

Release: v0.8.0.

A batch run is work that is not an agent, for example a job that converts files, builds a search index or exports a report. You can run this work as an [Agent](agent-runs.md). The run then gets the controls of an Agent run: the egress proxy, the zone rule and the spend budget of the namespace.

This page shows the 3 controls together. Each control has its own page with the full rules:

| Part | Page |
|---|---|
| The Agent spec, the phases and the errors | [agent-runs.md](agent-runs.md) |
| The run identity and the output digest | [agent-output.md](agent-output.md) |
| The egress proxy and the spans | [traced-egress.md](traced-egress.md) |
| The zone of an egress host | [zones.md](zones.md#egress) |
| The spend and the egress bytes of a period | [spend-budgets.md](spend-budgets.md#egress-bytes) |

## Example

The namespace `library-jobs` has the batch runs. Each night, a run gets a public catalog file from `catalog.example.com`, writes an index file and ends.

### The install

Turn on the egress proxy as [traced-egress.md](traced-egress.md#turn-it-on) tells, and put the namespace in `workspace.networkPolicy.namespaces`. Give the install a zone, and give the hosts of other zones their zone:

```yaml
egressProxy:
  enabled: true
  clusterIP: 10.96.100.100
workspace:
  networkPolicy:
    namespaces: [library-jobs]
zone:
  name: zone-a
  egressHosts:
    mirror.zone-b.example.net: zone-b
```

A call of the run to `mirror.zone-b.example.net` gets the status 403 with the text `egress denied: EgressOutOfZone`. The proxy sends no byte to that host.

### The spend budget

A cluster admin writes the `SpendBudget` of the namespace:

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: SpendBudget
metadata:
  name: default
  namespace: library-jobs
spec:
  period: Day
  spend: "1"
  egressBytes: 2Gi
```

### The run

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: Agent
metadata:
  generateName: index-rebuild-
  namespace: library-jobs
spec:
  image: registry.example.com/index-tools:v1
  command:
  - sh
  - -c
  - curl -fsS https://catalog.example.com/catalog.json -o /tmp/catalog.json && build-index /tmp/catalog.json > /out/index.txt
  model: small-model
  budget: "0.01"
  deadlineSeconds: 1800
  output:
    path: /out/index.txt
  podTemplate:
    spec:
      volumes:
      - name: out
        persistentVolumeClaim:
          claimName: index-output
      containers:
      - name: agent
        volumeMounts:
        - name: out
          mountPath: /out
```

- `deadlineSeconds` is the time limit of the Job. The key of the run expires a short time after it.
- `output.path` is the index file. When the run ends, `status.output.sha256` has its digest. [agent-output.md](agent-output.md) has the rules for the volume and the file mode.
- `generateName` gives each run a new name. One Agent is one run.
- The run makes no model call. See "The smallest model and budget".

## The smallest model and budget

An Agent must have `model` or `models`, and a `budget`. Thus a batch run gets a gateway key, also if it makes no model call. The no-model Agent is [#613](https://github.com/mohanraj00/koodam/issues/613) (v0.8). Until then, use these values:

- `model`: one model route of the install. Use a low-cost route, because the key permits calls to it. The run does not have to call it.
- `budget`: a small value that is more than zero, for example `"0.01"`. With a `SpendBudget`, a budget of zero or less fails with the reason `Invalid`.

The budget has these effects:

- The gateway refuses each call of the key after the budget. Thus a small budget limits the cost of a model call that you do not expect.
- While the run is active, the ledger holds its budget in `reserved`. If the spend of the key does not settle after the end, the ledger counts the full budget. Thus a small budget keeps the room of the period for the other runs.

The pod gets the key in `OPENAI_API_KEY` and the other env of [gateway.md](gateway.md#what-the-pod-gets). The image does not have to read it. The controller blocks the key when the run ends.

## Start a run

Koodam does not start a run from a queue or a schedule. An external system creates the Agent, for example a CronJob, a workflow engine or a CI job. [#129](https://github.com/mohanraj00/koodam/issues/129) is the design of a schedule in Koodam.

A CronJob that starts the run each night:

```yaml
apiVersion: batch/v1
kind: CronJob
metadata:
  name: index-rebuild
  namespace: library-jobs
spec:
  schedule: "0 2 * * *"
  timeZone: Etc/UTC
  concurrencyPolicy: Forbid
  successfulJobsHistoryLimit: 8
  failedJobsHistoryLimit: 8
  jobTemplate:
    spec:
      template:
        spec:
          serviceAccountName: index-starter
          restartPolicy: Never
          containers:
          - name: start
            image: registry.example.com/kubectl:v1
            env:
            - name: JOB_NAME
              valueFrom:
                fieldRef:
                  fieldPath: metadata.labels['batch.kubernetes.io/job-name']
            command:
            - sh
            - -ec
            - |
              at=$(kubectl -n library-jobs get job "$JOB_NAME" -o 'jsonpath={.metadata.annotations.batch\.kubernetes\.io/cronjob-scheduled-timestamp}')
              test -n "$at"
              slot=$(date -u -d "$at" +%s)
              kubectl label --local -f /run/agent.yaml \
                batch.koodam.dev/schedule=index-rebuild batch.koodam.dev/slot="$slot" -o yaml |
                kubectl create -f -
            volumeMounts:
            - name: run
              mountPath: /run
          volumes:
          - name: run
            configMap:
              name: index-rebuild-agent
```

- The ConfigMap `index-rebuild-agent` has the Agent of "The run" as `agent.yaml`. Use `kubectl create`, not `kubectl apply`, because `apply` does not accept `generateName`.
- The starter image needs `kubectl` and GNU `date`. Kubernetes v1.32 or later gives each CronJob Job its scheduled timestamp in an annotation. Use the scheduled time, also if the Job starts late.
- The starter pod is not an Agent pod, so it does not get the egress proxy or the budget.
- Give the ServiceAccount `index-starter` these Role verbs in `library-jobs`: `get` on `batch/jobs` to read the timestamp, and `create` on `core.koodam.dev/agents` to start the run.

An operator reads the result from the Agent:

```sh
kubectl -n library-jobs get agent NAME -o jsonpath='{.status.phase} {.status.output.sha256}{"\n"}'
```

## Alerts for expected starts

The example exporter [collect.py](../examples/batch-alerts/collect.py) reads the CronJob, its starter Jobs and the Agents from the API. It reads an independent schedule declaration, also when the CronJob is suspended or absent. A CronJob's last successful time is evidence of the starter Job only. It does not show that an Agent succeeded.

Set the first expected slot to the UTC epoch time of the first date that you want to monitor. This example uses 02:00 UTC each day. The start limit is 300 seconds after each expected time. Keep the starter Jobs and Agents for the last 8 expected times, also if they fail. Use trusted starters with access to create the Agents. A retry uses the same schedule and slot labels as the first attempt, with a new Agent name. Do not set a retry's slot to the current time.

Run the exporter from a separate monitor host with Python 3.11 or later and `kubectl`. Give its account only `list` on `batch/cronjobs`, `batch/jobs` and `core.koodam.dev/agents` in the example namespace. Use a dedicated kubeconfig for that account. Configure node_exporter with its textfile collector in a private directory. Scrape the exporter through an authenticated, private endpoint. Each minute, update the file atomically. Set `FIRST_SLOT` and use the textfile directory of your install.

```sh
file="$TEXTFILE_DIR/koodam-batch.prom"
if python3 examples/batch-alerts/collect.py --namespace library-jobs \
    --cronjob index-rebuild --first-slot "$FIRST_SLOT" > "$file.tmp"
then
    mv "$file.tmp" "$file"
else
    rm -f "$file.tmp"
fi
```

The period defaults to 86400 seconds, and the exporter keeps at most 8 slots per invocation. Use one exporter invocation and file per declared schedule. For a weekly schedule, set the period to 604800 seconds. The period and the first time must match the declared schedule in UTC. This example does not parse arbitrary cron expressions. It assumes a fixed period.

Load [rules.yml](../examples/batch-alerts/rules.yml) into the Prometheus of the monitor. These rules are optional. The following gauges use only `namespace`, `cronjob` and, where specified, the expected epoch `slot`. The missed gauge also has a bounded `reason` label. No Agent name is a metric label.

| Metric (prefix `koodam_example_batch_`) | Evidence |
|---|---|
| `slot_missed{slot,reason}` | After the start limit, there is no Agent and either no starter Job (`missing_job`) or a starter Job but no Agent (`missing_agent`). |
| `slot_failed{slot}` | At least one Agent has phase `Failed` and none for the same slot has phase `Succeeded`. |
| `snapshot_timestamp_seconds` | The start time of a complete API read. An API read error makes no new sample. |
| `cronjob_present`, `cronjob_suspended` | The state of the CronJob in the API. |

The two alerts use only a snapshot less than 120 seconds old. Check for a missing or stale snapshot separately, for example with `absent(koodam_example_batch_snapshot_timestamp_seconds{namespace="library-jobs",cronjob="index-rebuild"}) or (time() - koodam_example_batch_snapshot_timestamp_seconds{namespace="library-jobs",cronjob="index-rebuild"} >= 120)`. A failed monitor read, a clock ahead of Prometheus, or a missing or stale sample is unknown. Do not treat it as a successful run. If you delete the declared history, the exporter cannot distinguish a missing start from a deleted record. Keep the history until the monitor has recorded the result. A Job in that history with no scheduled timestamp makes the read fail.

For `BatchStartMissed`, inspect the CronJob and Jobs of the source namespace:

```sh
kubectl -n library-jobs get cronjob index-rebuild
kubectl -n library-jobs get jobs
```

For `BatchRunFailed`, set `SLOT` to the slot value in the alert and list the names of the failed Agents:

```sh
kubectl -n library-jobs get agents \
  -l "batch.koodam.dev/schedule=index-rebuild,batch.koodam.dev/slot=$SLOT" \
  -o 'jsonpath={range .items[?(@.status.phase=="Failed")]}{.metadata.name}{"\n"}{end}'
```

Inspect the Agent status and its Job. A success for a later slot has no effect on an earlier failed slot. When a retry of the failed slot succeeds, the alert for that slot ends. An older slot leaves the metric after the declared retention window. Keep any still-open incident in the monitor's records.

`tests/test_batch_alerts.py` has expected slot fixtures. Run `promtool test rules rules.test.yml` from `examples/batch-alerts` to test the alerts with the recorded gauge samples.

## What the run gets

| Control | Applies to the run pod | Where you see it |
|---|---|---|
| Egress proxy | Yes. Each call goes through the proxy, and the NetworkPolicy blocks each other path. | The condition `TracedEgress=True` with the reason `Proxy`. The spans in `koodam trace agent/NAME`. |
| Zone of an egress host | Yes. The proxy refuses a host of a different zone. | The status 403 and the span with the result `denied` and the reason `EgressOutOfZone`. |
| Spend of the period | Yes. The run waits when the period has no room. | `Provisioned=False` with the reason `PeriodBudgetExceeded`. The `SpendBudget` status. |
| Egress bytes of the period | Yes. The run waits when `status.egressBytes` is at the limit or more. The run gets a cap of the remaining bytes. | The `SpendBudget` status `egressBytes`. The `runBytes` of each span. |
| Run budget of the key | Yes. | `status.usage` of the Agent. |
| Deadline | Yes. | The phase `Failed` and the Job condition. |
| Output digest | Yes. | `status.output`. |
| RBAC | Yes. The run Role has only `rules`. A batch run that does not read the API needs no `rules`. | The Role of the run. |

## The limits

- The Agent status has no egress byte count. The `SpendBudget` status has the count of all the runs of the period. The spans of a run have its count on each proxy pod (`runBytes`). [spend-budgets.md](spend-budgets.md#egress-bytes) has the limits of the count.
- The egress byte limit needs the egress proxy. With no proxy, `egressBytes` has no effect.
- The zone rule examines only the hosts in `zone.egressHosts`. A host with no entry follows the usual egress rules. [zones.md](zones.md#egress) has the rules.
- The run pod gets a gateway key, also if it makes no model call. See "The smallest model and budget".
- The pod of the external starter, for example a CronJob, is not an Agent pod. It gets none of these controls.
- Koodam does not start a run again after a failure. The starter creates a new Agent.

### Placement of an Agent pod

The zone placement policy examines only the pod template of an AppVersion. It does not examine the pod of an Agent or a Workspace. Item 3 of [#433](https://github.com/mohanraj00/koodam/issues/433) asks if it must.

The decision for this release:

- The placement policy does not apply to an Agent pod. `spec.podTemplate` can set a node selector and a node affinity, and Koodam does not examine them.
- The rule "one install is one zone" applies to the run: the run uses the gateway, the egress proxy and the zone of its install. The zone is a declared name. Koodam does not put the pod on a node of the zone.
- In a cluster with nodes of more than one zone, use a control of the cluster for the namespace of the runs. An example is a default node selector for each namespace.
- The answer of #433 to items 1 and 2 also decides item 3. If #433 adds a positive rule or a node selector from the controller, a later release applies it to the Agent pods, and this page changes.

## The test

`test/e2e/batch_test.go` is the kind test of this page. It installs the egress proxy, the zone `zone-a` and a host of `zone-b`, and a `SpendBudget` with `egressBytes`. A batch run with no model call then gets a public file and writes an index file. The test checks these items:

- The phase is `Succeeded`, and `status.output.sha256` is the digest that the run computed for its file.
- The condition `TracedEgress` is `True`.
- The call to the host of `zone-b` gets the status 403 with `EgressOutOfZone`, and its span has this reason.
- The egress bytes of the run are in the `SpendBudget` status.
- A second run waits with the reason `PeriodBudgetExceeded` when the period has no room.
