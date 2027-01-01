# An App with no claim check

Release: not in a release yet.

With the [signed claim check](apps.md#the-signed-claim-check), each App of the install refuses a request with no claim. Some Apps collect anonymous counts from many clients, and such a client has no session and no claim. For these Apps, the operator can permit requests with no claim. All other Apps keep the check.

An anonymous App still has the check pods of Koodam in front of it. They do not verify a claim. They limit the size and the rate of the requests, remove each header that can identify the sender, and write the App ingress span.

## Turn it on

```yaml
apps:
  enabled: true
  claimCheck:
    issuer: https://issuer.example.com
    audience: desk
    jwks: '{"keys":[...]}'
  anonymous:
  - app: dev/counts
    maxBodyBytes: 16384
    requestsPerSecond: 50
    burst: 50
```

| Field | Value |
|---|---|
| `app` | The App as `namespace/name`. Each App can be in the list one time. |
| `maxBodyBytes` | The maximum size of a request body in bytes, 1 or more. |
| `requestsPerSecond` | The rate limit of the full App, more than 0. |
| `burst` | The number of requests that the App can get at one time. The default is the rate, with a minimum of 1. |

The chart refuses the list with no issuer, and an item with no `app`, no `maxBodyBytes` or no `requestsPerSecond`. The manager does not start if a value is not valid or an App is in the list 2 times. There is no value for "no limit".

Only the operator can change the list. An App has no field for it, and an AppVersion or a pod template has no effect on it. If an author makes an App with a name that is not in the list, the App has the claim check. A person who can delete and make Apps in the namespace `dev` can make a different App with the name `counts`. Thus put only a namespace in the list whose authors you trust with an open endpoint.

If you add an App, remove it or change its `maxBodyBytes`, the check pods of that App are replaced. If you add an App or change its `maxBodyBytes`, the old pods and the new pods serve at the same time during the replacement. The pods of the App and the other Apps stay.

If you remove an App from the list, each old check pod stops before a new check pod starts. Thus the App gets no requests for a short time, and after this time each request needs a claim. If the new pods cannot start, the App stays closed. While an old pod stays, the condition `ClaimCheck` is `False` with the reason `AnonymousPods`.

## What a request gets

| Request | Status | `Koodam-Reason` | Outcome of the span |
|---|---|---|---|
| A request in the limits | The status of the App | none | `anonymous` |
| A request above the rate | `429`, with `Retry-After` | `AppRateLimited` | `AppRateLimited` |
| A body that is larger than `maxBodyBytes` | `413` | `BodyTooLarge` | `BodyTooLarge` |
| More than 200 open requests at one port of a check pod | `503` | `AppBusy` | `AppBusy` |

- The rate limit is first. Thus a request with a large body also uses the rate of the App.
- If the request has a `Content-Length` above the limit, the App gets nothing. If the request has no `Content-Length`, the check counts the bytes while it sends them. It stops at the limit, and the App can get the start of the body and then a closed connection. If the App answered before that, the sender gets the status of the App, and the span has the outcome `BodyTooLarge`.
- A request ends after 1 minute, with its answer. Then the check closes the request to the App. If the answer did not start, the sender gets `502` or a closed connection. Thus an anonymous App cannot send a longer stream.
- After an answer, the check reads the rest of the body for a maximum of 1 second. Then it closes the connection.
- The check removes the header `Upgrade`, because the data after a change of the protocol has no limit. Thus an anonymous App cannot use WebSocket.
- A token in the request has no effect. The check does not read it and does not send it to the App.

## What the App gets

The App gets no header of the claim check: no `Koodam-Caller`, `Koodam-Tenant`, `Koodam-Tenant-Token` and no header with the prefix `Koodam-Claim-`, also if the sender sets one. It also gets no `Authorization` header.

The App gets no address of the sender from the check. The check does not add the address of the connection, and it removes these headers, in each spelling:

- `Forwarded` and `Via`;
- each header with a name that ends in `Forwarded-For`, `-Ip`, `-Ipv4`, `-Ipv6`, `-ClientIp`, `-SocketIp` or `-Address`, for example `X-Forwarded-For`, `X-Real-Ip`, `True-Client-Ip`, `Cf-Connecting-Ip` and `X-Envoy-External-Address`.

A proxy can use a different name for the address. Then configure the proxy to remove that header.

The App still gets `X-Forwarded-Host` and `X-Forwarded-Proto`. It also gets each other header of the sender, for example `User-Agent` and `Cookie`, and the query and the body. The App must not record these if they can identify a person.

An anonymous App has no tenant. With `apps.claimCheck.tenantClaim` and `apps.claimCheck.tenantToken`, the egress proxy refuses its model calls with `TenantTokenMissing`. Thus a sender with no identity cannot spend the model budget of the App.

## The rate limit of the App

The limit is for the full App, not for one sender and not for one check pod.

**The check pods do not share a count.** The controller divides the rate by the number of check pods that serve the App, and each pod applies its part. This is the same rule as for the [rate of a tenant](tenants.md). The number is the sum for each version of the App with a weight: `spec.replicas`, or `spec.scale.maxReplicas` for a version with a scale, with a maximum of 10 for each version. The burst of a pod is the burst divided by this number, to the next full number.

The division gives these errors. `R` is the rate, `B` is the burst and `n` is the number of check pods.

| Case | The App gets |
|---|---|
| The requests go to the pods in equal parts | `R`, with at most `B + n - 1` requests in the first burst |
| The requests go to the pods in different parts | Less than `R`. If all requests go to 1 pod, the App gets `R / n` |
| The versions have a number of pods that does not agree with their weights | Less than `R` |
| A version with a scale has fewer App pods than `maxReplicas` | `R`, because the number of check pods does not follow the scale |
| The version has fewer check pods than it asks for (`ClaimCheckFewer`) | Less than `R` |
| A check pod starts again | One more burst of that pod, at most `B / n` to the next full number |
| New check pods replace the old ones, and the two serve at the same time | For some time, at most `2 * R`, and the burst of each new pod |
| The number of pods goes from `n` to a larger number `m` | For some time, at most `R + R * (m - n) / m`, which is less than `2 * R` |

The last case ends when each old pod reads its new limit. The limit is in a ConfigMap, and the kubelet can take more than 1 minute to update it. A pod reads the file each 10 seconds. If the number of pods becomes smaller, the App gets less than `R` for this time.

**A pod with no limit does not serve.** A check pod does not start if the limits file is missing, is not valid or has no limit for the anonymous App. If a later file is not valid, the pod keeps its last valid limit and writes an error with no content of the file. Thus an error of the file never gives the App unlimited requests.

## The record of a request

The check writes one [App ingress span](app-ingress-spans.md) for each request, with the outcome of the table above. The span has no caller, no tenant and no address of the sender. It has no path, query, header or body, as each App ingress span.

The condition `ClaimCheck` of each version of the App is `False` with the reason `Anonymous`. Thus a reader of the status sees that the App has no claim check.

The server of the check writes no error of a connection for an anonymous App, because such an error can have the address of the sender.

## The logs in front of the check

The Gateway and the load balancer are in front of Koodam, and Koodam does not install them. These logs can keep the address of a sender:

| Log | How to stop it |
|---|---|
| The access log of the Envoy proxy. With Envoy Gateway, the default format has `X-Forwarded-For` and the address of the connection. | Set `spec.telemetry.accessLog.disable: true` in the `EnvoyProxy` resource of the Gateway, or set a format with no address in `spec.telemetry.accessLog.settings`. |
| The access log of a cloud load balancer or a CDN | Turn it off at the provider, or remove the address there. |
| The flow logs of the cluster network | Turn them off for the network of the Gateway. |

The setting of Envoy Gateway applies to a Gateway, not to one App. To keep the access log of the other Apps, use a separate Gateway for the anonymous App.

## Limits

- **Anyone can send false messages.** The check cannot tell a real client from a different sender. The App must check the content of each message, and it must not trust a count as exact.
- **One sender can use the full rate.** Then the other senders get `429`. A limit for each sender needs its address, and the check does not use it. Put a limit for each address in front of the Gateway if you need one.
- **The model budget needs the tenant token.** If `apps.claimCheck.tenantToken` is `false` or `apps.claimCheck.tenantClaim` is empty, the egress proxy does not refuse the model calls of an anonymous App. Then a sender with no identity can use the model budget of the App. Set the two values in an install that has an anonymous App.
- The check does not read a zone. In an install with `zone.requireClaim`, an anonymous App also gets requests from a different zone.
- The rate limit protects the App. The check pods also limit the time and the number of the open requests. These limits do not protect the Gateway and the check pods from a large number of connections.
