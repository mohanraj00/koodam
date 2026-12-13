# Traced egress

Release: v0.8.0.

With traced egress, each call from an Agent run pod or a Workspace pod to the internet or to the gateway goes through the Koodam egress proxy. The proxy writes a span for each call. The span has the namespace, the pod and the run of the source pod. Thus you can see which run called which host, and when.

Traced egress is off by default. This page tells how it operates, how to turn it on, and its limits.

## How it operates

The chart adds the egress proxy (a Deployment and a Service with a fixed ClusterIP). The controller gets the proxy address and changes each Agent run pod and each Workspace pod:

1. The pod DNS server is the proxy. The controller sets `dnsPolicy: None` and removes the `dnsConfig` and the `hostAliases` of `spec.podTemplate`.
2. The proxy sends a name in the cluster domain to the cluster DNS. It answers each other name with its own IP address.
3. Thus a call to `example.com` goes to the proxy. The proxy reads the host from the TLS SNI or the HTTP `Host` header. Then it connects to the real host and writes a span.
4. The gateway URL of the pod is the `/llm` route of the proxy. The proxy sends the model call to the gateway and writes a span of the kind `llm`.
5. A NetworkPolicy makes the pod egress default-deny. The pod can send only to the proxy, the API server and the rules of `extraEgress`.
6. [The start guard](#the-start-guard) is the first init container of the pod. The other containers start after the NetworkPolicy is active.

The proxy also accepts an explicit proxy call (`HTTPS_PROXY` and CONNECT) on its proxy port.

| Service port | Use |
| --- | --- |
| `egressProxy.port` (3128) | The explicit proxy, CONNECT and the `/llm` route to the gateway. |
| 53, UDP and TCP | The DNS responder. |
| 443 | TLS. The proxy reads the SNI and does not decrypt the call. |
| 80 | Plain HTTP. |

Each proxy pod also has a private totals port (`egressProxy.totalsPort`, 8082). The Service does not have it. Only the controller reads the egress bytes of a run from it. See [Egress bytes](spend-budgets.md#egress-bytes).

The proxy identifies the source pod from the source IP address, with a watch on the pods. It does not use a header from the pod for the identity. Each Agent and Workspace status has the condition `TracedEgress`. It is `True` with the reason `Proxy` if the pods use the proxy, and `False` with the reason `NoProxy` if they do not.

## Host refusals

If a bound Profile has an [egress host list](profiles.md#egress-host-list), the proxy checks the requested host and port before it sends the call. A Profile update or delete applies to the calls that start after the proxy receives the change.

For HTTP and CONNECT, the proxy returns 403 with the text `egress denied: EgressHostNotAllowed`. For transparent TLS, the proxy closes the connection. The span has the result `denied` and the reason `EgressHostNotAllowed`.

The zone and address rules also apply to hosts in the list. The proxy checks the resolved addresses on each new connection. The `/llm/` route uses its configured gateway.

## The connection limits

Each proxy pod has these limits. A limit applies to each listener separately: the proxy port, the transparent TLS listener and the transparent HTTP listener.

| Limit | Value | At the limit |
|---|---|---|
| Open connections from one pod | 64 | The proxy closes a new connection of the pod. The reason of the span is `connection limit`. |
| Open connections from one namespace | `egressProxy.maxConnectionsPerNamespace`, 256 by default | The proxy closes a new connection of the namespace. The reason of the span is `namespace connection limit`. |
| Open connections in total | 1024 | The TLS listener closes a new connection. The other two listeners accept no new connection until one ends. |
| The life of a tunnel or of a plain HTTP call | `egressProxy.maxLife`, 24 hours by default | The proxy closes the connection, also while bytes move. The reason of the span is `maximum life`. |

- All the sources that the proxy cannot identify share one namespace limit.
- The proxy closes the connection after each refusal, so a refused pod does not hold a place.
- If a pod connects again and again at a connection limit, the proxy writes a maximum of one span for each second, kind and reason. Thus the number of these spans is not the number of the refused connections.
- The limit of the life does not apply to a model call to the gateway.
- Four namespaces at the default limit can use a full listener. If you have more namespaces with many connections, decrease `maxConnectionsPerNamespace` or increase `egressProxy.replicas`.
- If `workspace.networkPolicy.namespaces` has namespaces, only the Agent, Workspace and App pods of these namespaces can connect to the proxy.

## Turn it on

1. Use a CNI that enforces NetworkPolicy, for example Calico, Cilium or the kindnet of kind.
2. Select a free IPv4 address in the Service range of the cluster for `egressProxy.clusterIP`.
3. Get the endpoint addresses of the API server:

   ```sh
   kubectl get endpointslices -n default -l kubernetes.io/service-name=kubernetes
   ```

4. Add the values below, and run `helm upgrade`. Put each namespace with Agents or Workspaces in `workspace.networkPolicy.namespaces`, also a namespace with no Profile.

> **Caution:** Do not omit a namespace that has Agents. The proxy watches the pods only in these namespaces, and only these namespaces get the NetworkPolicy. An Agent in a different namespace gets the proxy DNS address, but the NetworkPolicy of the proxy refuses its connections and its DNS queries.

```yaml
egressProxy:
  enabled: true
  clusterIP: 10.96.100.100
  networkPolicy:
    apiServer:
    - to:
      - ipBlock:
          cidr: 172.18.0.2/32
      ports:
      - protocol: TCP
        port: 6443
workspace:
  networkPolicy:
    namespaces: [dev-sample]
```

The new pods use the proxy. A Workspace pod starts again with the new DNS and the new gateway URL. [charts/koodam/README.md](../charts/koodam/README.md#values) has each `egressProxy` value. [The Workspace network](profiles.md#with-the-egress-proxy) has the NetworkPolicy rules.

> **Caution:** Do not add the gateway to `workspace.networkPolicy.extraEgress`. A call through `extraEgress` goes direct to the peer and has no span.

## The start guard

The Kubernetes API does not show when the network plugin applies the NetworkPolicy of a new pod. Thus the first init container of each App, Agent and Workspace pod, `koodam-start-guard`, waits for the policy. It connects to the proxy port, which the policy permits, and to the port 8081 of the proxy, which the policy forbids. It ends when the proxy port answers and the port 8081 does not, for 2 seconds without a break. The proxy accepts each connection to the port 8081 and closes it immediately. Each other container of the pod starts after that, also an init container or a sidecar of `podTemplate`.

The guard is in each App pod, and in the Agent and Workspace pods of the namespaces in `workspace.networkPolicy.namespaces`. It is on by default with the egress proxy. It uses the image of the controller, so these pods must be able to pull this image. If the image needs a pull secret, put the secret in `imagePullSecrets` of `podTemplate`. A gate pod has no `podTemplate`: it uses the `imagePullSecrets` of the ServiceAccount `default` of its namespace.

Koodam uses the container name `koodam-start-guard`, so a `podTemplate` cannot have a container with this name.

**The gate pod.** The pod of an [evidence gate](evidence-gate.md) also has the guard. Its policy does not permit the proxy port. Thus the proxy has the port 8083. It also accepts a connection and closes it immediately. The two ports read nothing and send nothing, so a pod cannot use them for a different purpose. The policy of the gate pod permits the port 8083 and forbids the port 8081. The condition `Evidence` of the AppVersion shows the reason if the gate pod does not start.

**The start time.** A pod usually starts 2 to 3 seconds later. The maximum in the tests was 4.6 seconds ([results](results/start-guard.json)). This time is a part of `deadlineSeconds` of an Agent run. Add it for a run with a short limit. A scale-up of an App and the start of a Workspace also take this time.

**The proxy is not available.** A new pod waits until the proxy answers, and then it starts by itself. An App that makes no calls also waits. The pods that already run do not change. An Agent run that waits stops at `deadlineSeconds`.

**The condition `StartGuard`.** The Agent, the AppVersion and the Workspace have this condition while the guard keeps a pod from its start. An Agent keeps the condition if the guard failed the run. For a gate pod, the AppVersion has the text in the condition `Evidence` and not in this condition. A Warning event of the resource gives the same reason. The condition is `False`, with one of these reasons:

| Reason | Cause | Action |
| --- | --- | --- |
| `EgressProxyNotReachable` | The guard runs for 15 seconds or more. The proxy does not answer, a policy blocks the connection to it, or the policy of the pod is not active yet. | Examine the proxy pods. Then examine your own policies on the proxy namespace and on the pod: they must permit the proxy port, and TCP port 8083 for a gate pod. The pod starts by itself after the connection works. |
| `PolicyNotActive` | The guard could connect to port 8081 of the proxy for 1 minute in total, so no policy blocked it. The guard ended with an error, and no container of the user started. A run fails, and you can start it again. Kubernetes starts the guard of an App or a Workspace again. | Use a network plugin that enforces NetworkPolicy. Examine `workspace.networkPolicy.extraEgress` and the other policies that select the pod: no rule can permit TCP port 8081 of the proxy pods. If other pods start correctly, refer to the limit about the IP address below. |

The chart refuses a rule of `workspace.networkPolicy.extraEgress` that permits TCP port 8081 to each address. It cannot find each such rule, for example a namespace selector or an address range that includes the proxy pods.

To turn the guard off, set `egressProxy.startGuard.enabled` to `false`. The containers of a pod then start with no wait for the policy. If the pod of a Workspace waited for the guard before this change, it can stay in this state. Delete the pod, and Kubernetes makes it again with no guard.

**The limits of the guard:**

- It tests the egress of the pod over IPv4. It does not test the ingress or IPv6.
- The 2 seconds are a fixed time. They are not a guarantee for each network plugin.
- It shows that the plugin applies a policy that blocks port 8081. It does not test each rule of the policy.
- A network plugin can apply the policy of a wrong pod. An ended pod that still exists, for example the pod of a Job, keeps its IP address in the Kubernetes API, and a new pod can get the same address. The plugin of kind can then use the policy of the ended pod until the new pod is in the phase `Running`. If that policy permits port 8081 or forbids the proxy port, the new pod does not start. Delete the ended pod, or delete the new pod to get a different address. For example, the policy of an ended gate pod forbids the proxy port, and the policy of an ended Agent pod forbids port 8083, which a gate pod needs.
- It runs one time, at the start of the pod. It does not test a later change of a policy.
- It cannot help after the start. A network plugin can permit traffic that the policy forbids when the plugin is overloaded or stalls, at any time of the life of a pod. For example, the plugin of kind sets `FailOpen` in its packet queue, so the kernel accepts a packet when the queue is full. If your workloads need a policy without this exception, use a plugin that drops a packet in this state.
- It does not run in the pods of the claim check. These pods run only code of Koodam.
- With no egress proxy, no pod has the guard, also if the pod has a NetworkPolicy of Koodam.
- It needs a proxy whose port 8081 answers. If a different policy blocks this port at the proxy pods, or if the proxy is from a release with no guard, the guard can end with no test of the pod policy.
- The tests use the network plugin of kind and Calico v3.33.1, each on a cluster with one node ([results](results/start-guard.json)). Do your own test on a different plugin.

## Read the spans

The proxy writes each span as one JSON line in its log. [The egress span contract](egress-spans.md) has the fields, the kinds, the results and the version rules.

`koodam trace` reads the spans of an Agent or a Workspace from the proxy logs:

```sh
koodam trace agent/my-run
koodam trace workspace/dev --json --since 2026-10-23T09:00:00Z > spans.jsonl
koodam trace my-run -f
```

`koodam trace app/NAME` reads the spans of all versions of an App. The App identity of a span comes only from the reserved pod labels `koodam.dev/app` and `koodam.dev/app-version`. This is not a complete App integration: #183 still needs the App wiring in production, default-deny ingress and egress, proxy steering and the Nookku correlation. [The App pods](egress-spans.md#app-pods-183) has the rules.

Your account needs `list` on `pods` and `get` on `pods/log` in the namespace of the proxy. [The CLI](cli.md#traced-egress) has the flags.

[Koodam with Nookku](nookku.md) tells how Nookku uses the spans to check the calls of a harness, and how to run Nookku in a Workspace.

## The evidence

The traced egress spike (#8) decided go on 2026-10-22. The results of its confirmatory run are in the file `score-test2.json` in the private spike repository of the maintainer:

- 360 of 360 planted calls had a span with the correct run, with 0 wrong spans.
- 0 of 23 bypass attempts got through. With no NetworkPolicy, 20 of 21 attempts got through.
- The p95 delay that the proxy added was 1.239 ms for HTTPS and 0.235 ms for ingress. For the `llm` calls, the p95 with the proxy was 0.444 ms less than the direct p95.

The e2e test `Traced egress` (#145) does the same checks on kind for each change. It makes planted calls from an Agent pod and a Workspace pod and checks their spans in `koodam trace`. It also makes each bypass attempt from both pods, after the same attempt works from a control pod with no policy.

## Limits

- A span is metadata. The proxy does not decrypt TLS, so a span has no path, no header and no body of an HTTPS call.
- The proxy does not block DNS over HTTPS or other tunnels inside an HTTPS call. It records the host of each call.
- A call to the API server, a call to an `extraEgress` peer and a call to 127.0.0.1 in the pod have no span.
- The pod has no direct IPv6 egress. The e2e test does not test IPv6.
- The proxy permits only the ports in `egressProxy.httpPorts` and `egressProxy.connectPorts`. Thus `git` over SSH on port 22 does not work. Use HTTPS for git.
- A managed cluster can have more paths out of a pod, for example the cloud metadata service, a node-local DNS cache or a public API server address. Make sure that the NetworkPolicy blocks each path before you trust the spans. The e2e test checks kind only.
- An external database, or an app at a private address outside `extraEgress`, does not work in an Agent pod or a Workspace pod with the egress proxy. For an App pod, add a NetworkPolicy ([An App with a database](app-database.md)). That traffic has no span.
