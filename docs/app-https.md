# An App with a public HTTPS address

Release: not in a release yet.

This page tells how to give an [App](apps.md) a public HTTPS address: the Gateway, the certificate, the DNS record and the controls that must be on before that. The chart does not install a Gateway API implementation, a certificate tool or a DNS tool.

The example is a library App in the namespace `library`. It serves `https://books.example.com`. The `Gateway` and the certificate are in the namespace `public-gateway`, to which only the operator has access.

## Before the App has a public address

Each person on the internet can send a request to a public address. Make sure that these controls are on:

| Control | Value | Why |
|---|---|---|
| The claim check | `apps.claimCheck` with `issuer`, `audience` and `jwks` | A request with no valid token gets the status 401, and it does not get to the App. With no issuer, each request gets to the App. See [The signed claim check](apps.md#the-signed-claim-check). |
| The egress proxy | `egressProxy.enabled=true` | Each version gets a NetworkPolicy. Only the check pods of the version can open a connection to its pods. The claim check does not start without the proxy. |
| A network plugin that enforces NetworkPolicy | The cluster | With no such plugin, a pod of the cluster can call the App with no token. |
| The start guard | `egressProxy.startGuard.enabled=true`, the default | The containers of a pod start only after its NetworkPolicy is active ([The start guard](traced-egress.md#the-start-guard)). |
| The limit of each tenant | `apps.claimCheck.tenantClaim`, `tenants.refuseUnknown: true`, and a `TenantQuota` with `spend` and `rateLimit` for each tenant | One caller with a valid token cannot use the rate or the budget of each other caller. `tenants.defaultQuota` gives only a rate limit, with no budget for each period. See [tenants.md](tenants.md). |
| The budget of each version | `spec.budgetPerDay` | It limits the cost of the model calls of the App. |
| The listener admits only the namespace of the App | `allowedRoutes` of the `Gateway` | See [Limits](#limits). |

Examine the condition `ClaimCheck` of each version. It must be `True`:

```sh
kubectl get appversion -n library library-v1 \
  -o jsonpath='{.status.conditions[?(@.type=="ClaimCheck")].status}{"\n"}'
```

## Connect the App to the Gateway

Set these values of the chart. `apps.ingressNamespaces` has the namespace of the pods that carry the traffic of the Gateway. For some implementations, that is not the namespace of the `Gateway` object. With Envoy Gateway, the default is `envoy-gateway-system`.

```yaml
egressProxy:
  enabled: true
  clusterIP: 10.96.0.50
workspace:
  networkPolicy:
    namespaces: [library]
apps:
  enabled: true
  ingressNamespaces: [envoy-gateway-system]
  claimCheck:
    issuer: https://issuer.example.com
    audience: library
    jwks: '{"keys":[...]}'
```

`egressProxy.clusterIP` is a free address of the Service range of your cluster ([traced-egress.md](traced-egress.md)).

## The Gateway

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: public
  namespace: public-gateway
spec:
  gatewayClassName: my-class
  listeners:
  - name: https
    protocol: HTTPS
    port: 443
    hostname: books.example.com
    tls:
      mode: Terminate
      certificateRefs:
      - name: books-tls
    allowedRoutes:
      namespaces:
        from: Selector
        selector:
          matchLabels:
            kubernetes.io/metadata.name: library
```

The listener has one host name, and it admits only the routes of the namespace `library`. The API server sets the label `kubernetes.io/metadata.name` on each namespace, and a user cannot change its value.

The App names the `Gateway`, its namespace and the listener:

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: App
metadata:
  name: library
  namespace: library
spec:
  endpoints:
  - name: web
    gateway:
      name: public
      namespace: public-gateway
      sectionName: https
    hostnames: [books.example.com]
    port: http
    versions:
    - name: library-v1
      weight: 1
```

Wait until the route state of the endpoint is `Accepted`:

```sh
kubectl get app -n library library -o jsonpath='{.status.endpoints[0].routeState}{"\n"}'
```

### Port 80

With no HTTP listener, the Gateway does not serve port 80. This is the smallest configuration. If people type the address with no `https://`, add an HTTP listener that only redirects. Its routes come only from the namespace of the `Gateway`, so an App cannot serve a page with no TLS:

```yaml
  - name: http
    protocol: HTTP
    port: 80
    hostname: books.example.com
    allowedRoutes:
      namespaces:
        from: Same
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: redirect
  namespace: public-gateway
spec:
  parentRefs:
  - name: public
    sectionName: http
  hostnames: [books.example.com]
  rules:
  - filters:
    - type: RequestRedirect
      requestRedirect:
        scheme: https
        statusCode: 301
```

A client that sends its token to port 80 sends it with no encryption before it gets the redirect. Give the `https://` address to each client.

## The certificate

The listener reads the certificate and its private key from a Secret of the type `kubernetes.io/tls`, in the namespace of the `Gateway`:

```sh
kubectl create secret tls books-tls -n public-gateway --cert=books.crt --key=books.key
```

To replace the certificate, change the data of the Secret. The Gateway uses the new certificate for the next connection. The pods of the App and of its claim check do not start again.

```sh
kubectl create secret tls books-tls -n public-gateway --cert=books.crt --key=books.key \
  --dry-run=client -o yaml | kubectl apply -f -
```

### Automatic renewal

Each tool that writes the Secret is sufficient. This example uses [cert-manager](https://cert-manager.io), which is an option and not a part of koodam. The kind test does not run it. The `ClusterIssuer` with the name `my-issuer` is yours:

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: books
  namespace: public-gateway
spec:
  secretName: books-tls
  dnsNames: [books.example.com]
  issuerRef:
    name: my-issuer
    kind: ClusterIssuer
```

An issuer that proves the host name through DNS needs no HTTP listener. An issuer that proves it through HTTP needs port 80.

## The DNS record

Read the address of the `Gateway`:

```sh
kubectl get gateway -n public-gateway public -o jsonpath='{.status.addresses[0].value}{"\n"}'
```

If the address is an IP address, make an `A` or an `AAAA` record for `books.example.com`. If it is a host name, make a `CNAME` record. If there is no address, the cluster has no load balancer for the Service of the Gateway.

## Examine the address

A call with no token must get 401, and a call with a token must get the page:

```sh
curl -s -o /dev/null -w '%{http_code}\n' https://books.example.com/
curl -s -H "Authorization: Bearer $TOKEN" https://books.example.com/
```

If the first call gets a page, the claim check is not on. A client that knows the address of the Gateway can still connect with no DNS record. Do these steps in this sequence:

1. Remove the endpoint `web` from `spec.endpoints` of the App. The controller deletes its `HTTPRoute` `kd-library.web`.
2. Examine the Gateway address again. Use the address of [The DNS record](#the-dns-record). The call must not get the page:

   ```sh
   curl -sk -o /dev/null -w '%{http_code}\n' --resolve books.example.com:443:<address> https://books.example.com/
   ```

3. Correct the values of the claim check, and examine the condition `ClaimCheck` of each version.
4. Add the endpoint again, and do the two calls of this section again.

## Limits

- **Routes of the same namespace.** The listener admits each `HTTPRoute` of the namespace `library`, not only the route of the App. A person who can make an `HTTPRoute` there can put a different Service behind a path of the host name, with no claim check. Give the permission to make an `HTTPRoute` in that namespace to the operator only. A listener that admits several namespaces gives each of them each host name of the listener ([#559](https://github.com/mohanraj00/koodam/issues/559)).
- **Traffic with no token.** The claim check refuses such a request, but the Gateway and the check pods do the work for it. Koodam has no rate limit for a caller with no valid token. Use the limits of your Gateway or of your load balancer.
- **Encryption in the cluster.** TLS ends at the Gateway. The connections from the Gateway to the check pod and from the check pod to the App have no TLS from koodam. A person who can read the pod network can read the requests.
- **The token.** The check reads a bearer token from the `Authorization` header. A browser does not send this header for a page that a person opens. Thus the App of this page is for a client that has a token, for example a mobile app or a script. For a person in a browser, put a sign-in in front of the check ([Browser sign-in for an App](app-signin.md)).
- **A new key of the issuer.** A change of `apps.claimCheck.jwks` needs a `helm upgrade` ([The signed claim check](apps.md#the-signed-claim-check)).

## What the kind test shows

The spec "serves an App at an HTTPS address, and takes a new certificate with no restart" in `test/e2e/app_test.go` uses Envoy Gateway and a test certificate authority. It needs no public DNS name and no external certificate service. It shows that:

- a call through the HTTPS listener with a valid token gets an answer of the App;
- a call with no token gets 401;
- port 80 redirects to the HTTPS address;
- the listener refuses the `HTTPRoute` of a different namespace with the same host name;
- the next connection after a change of the Secret uses the new certificate, and no pod of the App or of its claim check starts again.
