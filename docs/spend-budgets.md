# Spend budgets

Release: v0.7.4.

A `SpendBudget` gives one namespace a spend limit for each period. It is for the Agent runs of the namespace. Each run keeps its own `spec.budget`, which the gateway applies to the key of the run.

## What is active

- The `SpendBudget` API is in `main`, and the chart installs its CRD.
- The Agent controller keeps the ledger in the status, and a run waits when the period has no room. See "The ledger".
- `GET /v1/budgets` of the [spend API](spend-api.md#list-budgets) shows the ledger of each namespace.

## The spec

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: SpendBudget
metadata:
  name: default
  namespace: team-a
spec:
  period: Day
  spend: "25"
  egressBytes: 10Gi
  egressBytesPerRun: 4Gi
  egressAtCap: Close
```

- The name must be `default`. Thus a namespace has only one SpendBudget.
- `period` is `Day` (the default) or `Month`. A period starts at 00:00 UTC, on each day or on the first day of each month. These are the UTC dates of the [spend API](spend-api.md).
- `spend` is the limit, in the currency of the gateway price table. It must be more than zero.
- `egressBytes` is optional. It limits the egress bytes of the Agent runs in the period. It must be more than zero, and it needs the egress proxy. See "Egress bytes".
- `egressBytesPerRun` is optional. It is the egress bytes that the ledger reserves for each run, and the cap of the run. It needs `egressBytes`. It must be more than zero and not more than `egressBytes`. See "The hard limit".
- `egressAtCap` is optional. It is `Refuse` (the default) or `Close`. With `Close`, the proxy closes the open connections of a run at its cap. See "The hard limit".

## The status

The Agent controller writes the status. It has these fields:

- `periodStart` and `periodEnd`: the current period.
- `spend`: the settled spend of the runs that started in the period and ended.
- `reserved`: the sum of the budgets of the active runs of the period.
- `reservations`: one item for each active run, with its UID, its name and its budget. An item also has `egressBytes`, the egress reservation of the run, if the SpendBudget has `egressBytesPerRun`. The list has a maximum of 500 items.
- `egressBytes`: the egress bytes of the runs that started in the period and ended. See "Egress bytes".
- `egressReserved`: the sum of the egress reservations of the active runs of the period.
- `waitingRuns`: the count of the runs that waited for the budget at the last check.
- The conditions `Ready` and `BudgetExceeded`. `BudgetExceeded` is `True` with the reason `PeriodBudgetExceeded` when the last run that the controller checked had to wait.

## The ledger

The controller counts only the Agent runs. Workspace, AppVersion and TestKey keys keep their own daily budgets.

1. Before the controller makes the key of a run, it reads the SpendBudget of the namespace. With no SpendBudget, the run starts.
2. A run starts only if `spend + reserved + its budget` is not more than `spec.spend`. A run with a budget of zero or less fails with the reason `Invalid`, because a negative reservation would add room to the limit. The controller writes the reservation to the status before it makes the key. If the run budget changes before the key exists, the controller checks the new budget again. The status update with the `resourceVersion` is the lock. A Pending run with a key hash and no `status.budget` is from a version before the ledger. Its key can exist at the gateway with a budget that the ledger does not know. Thus the run fails with the reason `KeyBeforeLedger`, and the revoke blocks the key. Create the Agent again. With no SpendBudget, the key gets `spec.budget`.
3. A run that cannot start stays `Pending`. Its condition `Provisioned` is `False` with the reason `PeriodBudgetExceeded`, and the message gives the cause and the end of the period. The run does not fail, and the controller makes no key.
4. The controller checks a waiting run again when the SpendBudget changes, at the end of the period, and at the latest after one minute.
5. Waiting runs start in the order of their creation time. A run with a budget that is more than the limit never starts, but it does not stop the runs after it. Delete it, or raise the limit.
6. When a run ends or is deleted, the controller moves its reservation to `spend`, with the settled spend from the gateway. If the spend did not settle in the wait time, the controller counts the full run budget, because the gateway stops the run at that budget. A change of the status starts the check of the waiting runs. The condition `BudgetExceeded` of the SpendBudget has one message for all the waiting runs, so a new check of a run does not change the status.

The rules of the period:

- The spend of a run counts in the period where it started. At the end of a period, the controller drops the reservations of that period. A run of the old period keeps its own budget at the gateway, and its spend does not go into the new period.
- If the status has no period (a new SpendBudget, or a lost status after a restore), or if `spec.period` changes, the controller rebuilds the ledger from the Agents. It reads the Agents from the API server, not from its cache, because the cache can miss the key of a run that started a moment ago. It finds a change of `spec.period` also after the old period ended. A rebuild cannot see the spend of a deleted run. Thus, if the old period overlaps the new period, the rebuild keeps the old `spend` when it is more than the rebuilt spend. After a change from Month to Day, the spend of the day can then include spend from earlier days of the month. Each active run with a key gets a reservation of `status.budget`, the run budget that its key got. A later change of `spec.budget` does not change the key, so the rebuild does not use it. A run with a key and no valid `status.budget` got its key from a version before the ledger. For that run, the rebuild counts the full limit, so no other run starts until it ends. An ended run keeps its reservation until the revoke blocked its key and recorded its usage. Each ended run that started in the period adds its settled spend, or its full `status.budget` if the spend did not settle.
- The ledger has a maximum of 500 active runs. More runs wait. If a rebuild finds more than 500 active runs, the budget of each other run is in `reserved` with no reservation. The limit check counts that budget until the period ends.

## Egress bytes

`spec.egressBytes` limits the bytes that the Agent runs of the namespace send and receive through the [egress proxy](traced-egress.md) in the period. It has no effect without the egress proxy. With no `egressBytes`, the controller does not count the egress bytes, as before.

1. The proxy counts the bytes of each connection of a run in the 2 directions (`bytesIn + bytesOut`). It counts during the copy, so the total of a run includes the bytes of its open connections. After a `101` answer, the bytes of the upgraded connection count too. A model call on the `/llm` route does not count, because `spend` limits it.
2. A run starts only if `status.egressBytes` is less than `spec.egressBytes`. If not, the run waits with the reason `PeriodBudgetExceeded`, as for the spend.
3. The controller gives the run a cap: the remaining bytes of the period at the start of the run. With `egressBytesPerRun`, the cap is the reservation of the run. The cap is in the env variable `KOODAM_EGRESS_BYTES_CAP` of the container `agent`. The controller removes each value of this name that comes from the Agent spec.
4. When the total of the run on a proxy pod is at the cap or more, that proxy pod refuses each new connection of the run with the reason `EgressBytesCap`, also while a connection of the run is still open. With `egressAtCap: Refuse`, the open connections of the run continue until they end. Each proxy pod counts only its own connections. With no `egressBytesPerRun`, each proxy pod applies the full cap to its count. With `egressBytesPerRun`, each proxy pod applies a part of the cap. See "The hard limit".
5. At the revoke, the controller reads the total of the run from each ready proxy pod and adds the totals to `status.egressBytes`. The totals go in the place of the egress reservation of the run. If a ready proxy pod does not answer, the revoke fails and tries again. The run keeps its reservation and its finalizer until then.
6. A proxy pod that is not ready and not ended can have counts of the run. Thus the revoke also tries again for such a pod. 5 minutes after the end of the run (`status.completedAt`, or `status.revokedAt`), the controller counts the ready proxy pods only. It then records a Warning event with the reason `EgressTotalsPartial` on the Agent. The event gives the names of the proxy pods that it did not count.
7. A proxy pod that is deleted or ended lost its counts. The controller does not wait for it.
8. At the start of a new period, `status.egressBytes` is 0.

The proxy serves the totals on a private port (`egressProxy.totalsPort`, 8082). The proxy Service does not have this port, and the NetworkPolicy of the proxy permits only the controller pods to it. Each request needs a ServiceAccount token of the controller for the audience `koodam-egress-proxy`. The proxy checks the token with a TokenReview. The API server does not accept a token with this audience, so the proxy cannot use the token. Each span of a run also has `runID` and `runBytes`, so the span log keeps the totals after a restart of the proxy.

### The hard limit

With only `egressBytes`, the limit is a soft limit: concurrent runs do not reserve bytes, and an open connection continues at the cap. These 2 fields make it a hard limit:

- `egressBytesPerRun` reserves egress bytes for each run, as the ledger reserves the run budget for the spend. A run starts only if `status.egressBytes + status.egressReserved + spec.egressBytesPerRun` is not more than `spec.egressBytes`. If not, the run waits with the reason `PeriodBudgetExceeded`. The controller writes the reservation in the same status update as the spend reservation. The cap of the run is its reservation. The settle step at the revoke removes the reservation and adds the measured total of the run.
- With `egressBytesPerRun`, each proxy pod applies a part of the cap of the run: the cap divided by `egressProxy.replicas`. Then the sum of the proxy pods is not more than the cap. The controller gives the run the env variable `KOODAM_EGRESS_CAP_SPLIT=Replicas` in the container `agent`, and removes each value of this name that comes from the Agent spec. With no `egressBytesPerRun`, the run does not get this value, and each proxy pod applies the full cap.
- `egressAtCap: Close` closes each open connection of the run on a proxy pod when the total of the run on that pod comes to the cap that the pod applies. This applies to a CONNECT tunnel, a plain HTTP call and a transparent TLS connection. The span of such a connection has the result `denied` and the reason `EgressBytesCap`. The controller gives the value to the proxy in the env variable `KOODAM_EGRESS_AT_CAP` of the container `agent`, and removes each value of this name that comes from the Agent spec.

The bound: with the 2 fields, the egress bytes in the ledger of the runs that started in one period are not more than `spec.egressBytes`, plus the copy steps in progress. A copy step moves at most 32 KiB. Thus a run can go above its cap by at most 32 KiB for each direction of each connection that is open on a proxy pod when that pod closes the connections of the run. The proxy permits at most 64 open connections from one pod IP on each listener.

Example: `egressBytes: 10Gi`, `egressBytesPerRun: 4Gi`, `egressAtCap: Close` and 2 proxy pods. Two runs start, each with a cap of `4Gi` and a part of `2Gi` on each proxy pod. A third run waits, because `8Gi + 4Gi` is more than `10Gi`.

The cost of the part for each proxy pod: the Service sends each connection to one proxy pod. With `egressBytesPerRun`, a proxy pod can thus refuse or close a connection when the total of the run on all the proxy pods is between its cap divided by `egressProxy.replicas` and its cap.

The limits of the egress bytes:

- With no `egressBytesPerRun`, the concurrent runs of a period do not reserve bytes. Each run gets the remaining bytes at its start as its cap. Thus the runs together can go above the limit.
- With no `egressBytesPerRun`, each proxy pod counts only its own connections and applies the full cap to that count. With 2 proxy replicas, a run can move up to 2 times its cap before a refusal.
- With no `egressAtCap: Close`, an open connection can move bytes after the total of the run is at the cap, because the proxy refuses only new connections.
- A restart of a proxy pod sets the totals of that pod to 0, and a rollout of the proxy Deployment starts new pods with no totals. Then a run can move its cap again. Only an admin can cause this. The controller cannot read the old totals, but the span log has them. The same is true for a proxy pod that is deleted or ended, and for a proxy pod that is not ready 5 minutes after the end of the run.
- The proxy gets the count of its replicas from the chart value `egressProxy.replicas`. A scale of the proxy Deployment without the chart gives each proxy pod an incorrect part of the cap of a run with a reservation. With more pods than the value, such a run can go above its cap.
- A proxy pod keeps the total of a run while a pod of the run exists, and for 24 hours after the last pod of the run ends. Read the span log for a later count.
- A run keeps the cap that it got at its start. A change of `egressBytesPerRun` or `egressAtCap` applies only to the runs that start after the change. A run that started with no `egressBytesPerRun` has no reservation, and each proxy pod applies its full cap.
- A connection that is open at the revoke counts in `status.egressBytes` only with the bytes before the read of the controller. The span log has all its bytes.
- A rebuild of the ledger cannot count the egress bytes again. It keeps the old `status.egressBytes` only if the old period overlaps the new period. It keeps the egress reservations of the old status. For an active run that the old status does not have, for example after a lost status, it reserves the current `egressBytesPerRun`.
- A run can have a key and no egress reservation, for example if its period ended before its Job started. Such a run gets `egressBytesPerRun` as its cap, but not more than the bytes of the period that are not counted and not reserved. The ledger holds no reservation for it.
- For a plain HTTP call, the proxy counts only the body bytes. The request line and the headers do not count. For a CONNECT tunnel and a transparent TLS connection, all the bytes count.
- Only the Agent runs count. The Workspace and App pods do not count.

## Known limits

A rebuild of the ledger counts only the Agents that exist. Thus in these cases, the ledger can count less than the real spend of the period:

- An admin changes `spec.period` from Day to Month. The ledger of the month has the spend of the current day and the spend of the Agents that exist. The spend of deleted runs from the earlier days of the month is not in the ledger.
- A restore gives the SpendBudget no status, or a status of an earlier time. The rebuild cannot see the spend of the runs that a user deleted in the period.

In these cases, the spend of the period can go above the limit by the spend of the deleted runs. Do not delete the ended Agents of a period before a change of `spec.period` or a restore. [#430](https://github.com/mohanraj00/koodam/issues/430) tracks a ledger that does not depend on the Agents.

After an upgrade from a version before the ledger, a Pending run that already has a key hash and no `status.budget` fails with the reason `KeyBeforeLedger`. Its key can exist at the gateway with a budget that the ledger does not know, so the controller blocks the key. Create the Agent again.

## Who can write it

Only a cluster admin writes a SpendBudget. A user who can change the limit of a namespace can remove the limit.

- The chart gives the ClusterRole `<release>-spendbudget-viewer`, with `get`, `list` and `watch` only. Bind it to the users of a namespace with a RoleBinding.
- The chart has no write role for SpendBudget. No role of the chart has an aggregate label, so the Kubernetes roles `edit` and `admin` get no SpendBudget rule.
- `config/rbac/spendbudget_admin_role.yaml` is the write role for a kustomize install. Bind it only to cluster admins.

[threat-model.md](threat-model.md) has the threat row T11.

## Errors

| Object | Condition and reason | Meaning |
|---|---|---|
| SpendBudget | `BudgetExceeded=True`, `PeriodBudgetExceeded` | One or more runs wait for the budget. The message gives the end of the period. |
| SpendBudget | `BudgetExceeded=False`, `WithinLimit` | The runs fit in the budget. |
| Agent | `Provisioned=False`, `PeriodBudgetExceeded` | The run stays `Pending` until the budget has room. |
| Agent | `Provisioned=False`, `KeyBeforeLedger` | The key is older than the ledger. Create the Agent again. |

The API server refuses a name other than `default`, a `spend` that is not more than zero, and an `egressBytes` that is not more than zero. It also refuses an `egressBytesPerRun` that is not more than zero, that has no `egressBytes` or that is more than `egressBytes`, and an `egressAtCap` that is not `Refuse` or `Close`.
