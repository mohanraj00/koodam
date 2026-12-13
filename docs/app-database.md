# An App with a database

Release: v0.8.0.

This page tells how an [App](apps.md) connects to a database when the chart has the [egress proxy](traced-egress.md). The database is in the cluster, or it is at a fixed address outside the cluster. The App and its image are the same for the two locations. The steps use PostgreSQL on port 5432.

With the egress proxy, the NetworkPolicy of an AppVersion permits egress only to the proxy, and to the API server for a version with `template.rules`. The proxy does not carry database traffic. Thus you add a second NetworkPolicy that permits the database. NetworkPolicies add up, so the policy of the version stays as it is. Do not change that policy, because the controller owns it.

The value `workspace.networkPolicy.extraEgress` does not apply to App pods.

The example is a library App in the namespace `library`. It keeps its loans in PostgreSQL. The installation, the upgrade and the backup of the database are not a part of koodam.

## Before you start

- Use a network plugin that enforces NetworkPolicy for ingress and for egress.
- Name the namespace of the App in `workspace.networkPolicy.namespaces` ([Egress](apps.md#egress)).
- Get a permission to make NetworkPolicies in the namespace of the App. For an external database, you also need a permission to make EndpointSlices. The Kubernetes roles `edit` and `admin` do not give it on a new cluster.

## The connection string

The App reads its connection string from a Secret. Thus a new location needs no new image.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: library-db
  namespace: library
stringData:
  url: postgresql://librarian:<password>@library-db.library-db.svc.cluster.local:5432/library
---
apiVersion: core.koodam.dev/v1beta1
kind: App
metadata:
  name: library
  namespace: library
spec: {}
---
apiVersion: core.koodam.dev/v1beta1
kind: AppVersion
metadata:
  name: library-v1
  namespace: library
spec:
  appRef:
    name: library
  template:
    podTemplate:
      spec:
        containers:
        - name: app
          image: registry.example.com/library@sha256:<digest>
          ports:
          - name: http
            containerPort: 8080
          readinessProbe:
            httpGet:
              path: /healthz
              port: http
          env:
          - name: DATABASE_URL
            valueFrom:
              secretKeyRef:
                name: library-db
                key: url
```

[Apps](apps.md) has the endpoint and the weights of the App, which this example does not show.

A pod reads the variable only at its start. A change of the Secret does not start the pods again. For a new location, make a new Secret and a new version that names it. [Secrets from an external secret manager](external-secrets.md) has the steps to rotate the password.

## A database in the cluster

In this example, the database pods have the label `app: library-db` in the namespace `library-db`. A Service with the name `library-db` selects them.

1. Permit egress from the pods of the App to the database pods, on the database port only:

   ```yaml
   apiVersion: networking.k8s.io/v1
   kind: NetworkPolicy
   metadata:
     name: library-to-db
     namespace: library
   spec:
     podSelector:
       matchLabels:
         koodam.dev/app: library
     policyTypes: [Egress]
     egress:
     - to:
       - namespaceSelector:
           matchLabels:
             kubernetes.io/metadata.name: library-db
         podSelector:
           matchLabels:
             app: library-db
       ports:
       - protocol: TCP
         port: 5432
   ```

   The controller sets the label `koodam.dev/app` on each pod of each version of the App. Thus the policy also applies to the next version. To permit one version only, use the label `koodam.dev/app-version` with the name of the version.

   The port is the port of the database pod, not the port of the Service.

2. Permit ingress to the database pods only from the pods of the App:

   ```yaml
   apiVersion: networking.k8s.io/v1
   kind: NetworkPolicy
   metadata:
     name: library-db
     namespace: library-db
   spec:
     podSelector:
       matchLabels:
         app: library-db
     policyTypes: [Ingress]
     ingress:
     - from:
       - namespaceSelector:
           matchLabels:
             kubernetes.io/metadata.name: library
         podSelector:
           matchLabels:
             koodam.dev/app: library
       ports:
       - protocol: TCP
         port: 5432
   ```

   This policy blocks each other client of the database, for example a backup job. Add a rule for each client that you permit.

3. Use the full name of the Service in the connection string: `library-db.library-db.svc.cluster.local`. The proxy DNS sends a name in the cluster domain to the cluster DNS.

> **Caution:** Control who can make pods in the namespace of the App. The ingress rule selects a pod by its labels. A person who can make a pod there can give it the label `koodam.dev/app`.

## A database at a fixed address

An external name such as `db.example.com` does not work in an App pod. The DNS server of the pod is the proxy, and it answers each external name with its own address. The proxy has no port 5432, so the connection fails. Give the fixed address a name in the cluster domain. In this example, the address is `203.0.113.10`.

1. Make a headless Service with no selector, and an EndpointSlice with the address:

   ```yaml
   apiVersion: v1
   kind: Service
   metadata:
     name: library-db-external
     namespace: library
   spec:
     clusterIP: None
     ports:
     - name: postgres
       protocol: TCP
       port: 5432
   ---
   apiVersion: discovery.k8s.io/v1
   kind: EndpointSlice
   metadata:
     name: library-db-external-1
     namespace: library
     labels:
       kubernetes.io/service-name: library-db-external
       endpointslice.kubernetes.io/managed-by: library-operator
   addressType: IPv4
   ports:
   - name: postgres
     protocol: TCP
     port: 5432
   endpoints:
   - addresses: ["203.0.113.10"]
   ```

   The name `library-db-external.library.svc.cluster.local` now gives `203.0.113.10`. Keep `clusterIP: None`. With a ClusterIP, the node changes the destination address, and Kubernetes does not define if a network plugin applies an `ipBlock` before or after that change. With a headless Service, the App connects to the address itself.

2. Permit egress to the address, on the database port only:

   ```yaml
   apiVersion: networking.k8s.io/v1
   kind: NetworkPolicy
   metadata:
     name: library-to-db-external
     namespace: library
   spec:
     podSelector:
       matchLabels:
         koodam.dev/app: library
     policyTypes: [Egress]
     egress:
     - to:
       - ipBlock:
           cidr: 203.0.113.10/32
       ports:
       - protocol: TCP
         port: 5432
   ```

3. Make the Secret `library-db-external`. Its `url` uses the new name, and `ca.crt` has the certificate of the CA of the database:

   ```text
   postgresql://librarian:<password>@library-db-external.library.svc.cluster.local:5432/library?sslmode=verify-full&sslrootcert=/etc/library-db/ca.crt
   ```

4. Add the version `library-v2` with the same image. It names the new Secret, and it mounts the Secret at `/etc/library-db` for the CA certificate:

   ```yaml
   apiVersion: core.koodam.dev/v1beta1
   kind: AppVersion
   metadata:
     name: library-v2
     namespace: library
   spec:
     appRef:
       name: library
     template:
       podTemplate:
         spec:
           containers:
           - name: app
             image: registry.example.com/library@sha256:<digest>
             ports:
             - name: http
               containerPort: 8080
             readinessProbe:
               httpGet:
                 path: /healthz
                 port: http
             env:
             - name: DATABASE_URL
               valueFrom:
                 secretKeyRef:
                   name: library-db-external
                   key: url
             volumeMounts:
             - name: db
               mountPath: /etc/library-db
               readOnly: true
           volumes:
           - name: db
             secret:
               secretName: library-db-external
   ```

A NetworkPolicy of the cluster does not protect a database outside the cluster. Use the firewall of the database. Many clusters change the source address of a pod to the address of its node or of a NAT gateway. Then the firewall cannot tell the App from a different pod, so the password and TLS are necessary.

These steps need a fixed address. If the address changes, for example after a failover, the name still gives the old address, and the policy blocks the new address. The App cannot connect until you change the EndpointSlice and the `ipBlock` together. Koodam does not find the new address. To prevent this, use an address that stays the same after a failover, for example the address of a load balancer. If the standby server has its own fixed address, add it to the policy before the failover. Then only the EndpointSlice changes.

### The name in the certificate

With `sslmode=verify-full`, the client compares the host name of the connection string with the names in the server certificate. Use one of these paths:

| Host in the connection string | The certificate must have | Clients |
|---|---|---|
| The name of the headless Service | The name of the Service | Each client that uses the DNS of the pod |
| The public name, with the address in `hostaddr`, for example `host=db.example.com hostaddr=203.0.113.10` | The public name | libpq, and the drivers that use it |
| The address itself | The address, as an IP address name | Each client |

With `hostaddr`, libpq does not use the DNS, and it compares the certificate with `host`. The second and the third path need no Service and no EndpointSlice. They need the same NetworkPolicy. The test does not do the third path.

> **Caution:** Do not use `sslmode=require` or `sslmode=verify-ca` to remove a name error. `require` does not check the name, and `verify-ca` accepts each certificate of the CA.

## Move the database

1. Stop the writes, and copy the data to the new database.
2. Add the objects of the new location: the Service, the EndpointSlice, the NetworkPolicy and the Secret.
3. Add the new version with the same image and the new Secret. Move the weight to it.
4. [Retire](apps.md#retire-a-version) the old version.
5. Delete the egress NetworkPolicy and the Secret of the old location. Keep the ingress policy of a database in the cluster until you remove that database. Without the policy, other pods can connect to it.

Koodam does not copy data. While the two versions have a weight, each version writes to its own database. Thus do not divide the weight between them if the App writes data.

## Limits

- The database traffic goes direct to the database. It has no span, and `koodam trace` does not show it. The egress bytes of the proxy do not include it.
- The condition `TracedEgress` stays `True` with the reason `Proxy`. The controller examines only the NetworkPolicy that it makes for the version. It does not read the policies that you add. Thus the message of the condition still says that the egress is to the proxy only. To find each other path, list the policies: `kubectl get networkpolicies -n library`.
- The egress host list of a Profile and the zone rules of the proxy do not apply to the database traffic.
- A [quarantine](holds.md#the-quarantine) does not block the database traffic, because the proxy does not see it. To block it, delete the added NetworkPolicy, and close the open connections on the database.
- A standard NetworkPolicy has no host names. A database whose address changes without notice does not work with these steps.
- The steps are for IPv4.
- A removed NetworkPolicy blocks new connections. A network plugin can keep a connection that is open. To close it, stop the pod.

## The evidence

The kind test `App database` in `test/e2e/database_test.go` does these steps with the manifests in `test/e2e/testdata/app-database/`. The external database is a container on the Docker network of kind, outside the pod network. The test checks that:

- with no added policy, the App cannot connect to the two databases, and a pod with no policy can;
- with the added policy, the App writes and reads a row, and it cannot connect to a different port of the database or to a different peer;
- with the ingress policy, a pod that is not from the App cannot connect to the database in the cluster;
- the second version uses the same image with the external database, and the client checks the name in the certificate;
- the condition `TracedEgress` is `True` with the reason `Proxy` with and without the added policy.

The test uses the network plugin of kind only. On a different plugin, do the same checks before you trust the policy.
