# Stop an App

State: design for [#665](https://github.com/mohanraj00/koodam/issues/665). No release has this function.

An operator can need to stop an App fast, for example after a failed isolation check or a missed backup. An `AppStop` object stops the App with the same name. To start the App again, delete the object.

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: AppStop
metadata:
  name: shop
  namespace: shop
spec:
  reason: The backup of the night is missing.
  requestedBy: oncall@example.com
```

## Why a separate object

Kubernetes RBAC cannot limit a Role to one field. If the switch is a field of the App, a person who can set it can also change the routes of the App. Access to `AppStop` gives no access to the App, its pods, its logs or its Secrets.

## The fields

| Field | Rule |
|---|---|
| `metadata.name` | The name of the App in the same namespace. |
| `spec.reason` | Necessary. 1 to 256 characters. Do not write a credential or personal data in it. |
| `spec.requestedBy` | Necessary. The Kubernetes user name of the sender. An admission policy refuses a different name. |

- The spec cannot change. To change the reason, delete the object and make a new one. The App gets requests between the two steps.
- The object can exist before its App. Then the App starts in the stopped state.
- If a user deletes the App, the object stays. Thus a new App with the same name is also stopped.

## What a stop does

1. The App controller sends each route of the App to the stop responder. Each request gets status 503, the header `Koodam-Reason: AppStopped`, the header `Cache-Control: no-store` and a short fixed page. The page does not show the reason or the name of the sender.
2. The controller removes the check pods of each version, which closes the open connections through the claim check.
3. The controller changes the NetworkPolicy of each version to permit no ingress. Thus a pod in the cluster cannot make a new connection to the App pods.
4. It sets the condition `Stopped` of the App to `True` when the three steps are done, and it writes an event. The condition and the event have the reason and the sender.

If the responder is not available, the Gateway gives its own error. A request does not go to the App.

A start does the steps in the opposite sequence. The route goes to the App only after the check pods are ready. The event of the start does not have the name of the user who deleted the object. The audit log of the cluster has it.

## What a stop does not do

- The App pods continue, and they keep their gateway key. Work that an App does with no request can continue, and it can make model calls. To stop the pods and revoke the key, retire or delete the version ([apps.md](apps.md#retire-a-version)).
- With no egress proxy, a version has no NetworkPolicy. Then step 3 has no effect, and a pod in the cluster can connect to the Service of the version.
- With no claim check, step 2 has no effect. An open connection through the Gateway can continue until the client, the App or the Gateway closes it. The CNI decides if a policy change closes an open connection.
- A stop does not change a route that Koodam did not make.

## The Role

The chart makes the ClusterRole `<fullname>-app-stop` with these verbs: `get`, `list`, `watch`, `create` and `delete` on `appstops`, and no other resource. It has no binding and no aggregate label. The operator binds it in one namespace with a RoleBinding. The person can read the state in the status of the `AppStop`, and does not need access to the App.

`create` cannot have a limit to one object name. Thus the Role applies to each App in the namespace.

## The alert receiver

The receiver is a small Deployment that takes the webhook of Prometheus Alertmanager. It is off by default.

```yaml
apps:
  stop:
    receiver:
      enabled: true
      tokenSecret: {name: app-stop-receiver, key: token}
      alerts:
      - alert: BackupMissed
        namespace: shop
        app: shop
```

- The list gives the App for each alert name. The receiver uses no other label of the alert, so an alert cannot select a different App.
- An alert that is not in the list changes nothing. The receiver counts it in a metric with no alert name.
- The sender must give the bearer token. The receiver refuses a request with no correct token with status 401, and a body of more than 1 MiB with status 413.
- Only an alert with the state `firing` sets a stop. A `resolved` alert does not remove it, because a person must examine the App first.
- If the App has a stop, the receiver does not change it.
- The reason is `Alert <name>`, and the sender is the ServiceAccount of the receiver.
- Its Role permits only `create` on `appstops`, in the namespaces of the list.

## The access of the controller

| Resource | Verbs | Reason |
|---|---|---|
| `appstops` | `get`, `list`, `watch` | Read the stop of an App. |
| `appstops/status` | `update` | Show the state to a person who has only the stop Role. |
| `referencegrants`, only in the namespace of the responder | `get`, `create`, `delete` | Let the route of a stopped App use the Service of the responder. |

The responder has no ServiceAccount token.

## The parts

1. The `AppStop` kind, the admission policy and the Role.
2. The responder, the routes and the conditions.
3. The check pods and the NetworkPolicy.
4. The alert receiver.
5. The kind tests: the 503 page, the limit of the Role, the start, an alert in the list and an alert that is not in the list.
