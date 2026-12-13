# Secrets from an external secret manager

Release: not in a release yet.

An [App](apps.md) reads normal Kubernetes Secrets. This page tells how to keep the source of these values in an external secret manager, how to rotate a value, and what occurs when the source does not answer.

Koodam has no connection to a secret manager. A separate operator reads the external source and writes a Kubernetes Secret. The App then uses that Secret, as it uses each other Secret. The steps use [External Secrets Operator](https://external-secrets.io) 2.15.0 (Apache-2.0). It is not a dependency of koodam, and the koodam chart does not install it. A different operator that writes Kubernetes Secrets can do the same work, but the test does not examine it.

The example is a library App in the namespace `library`. The external source has its database connection string, with the password. [An App with a database](app-database.md) has the network steps for the database.

> **Caution:** This setup does not encrypt the Secrets in etcd. The operator writes the value into the cluster, and the API server keeps it in etcd as it keeps each other Secret. The encryption of Secrets at rest is a separate control of the cluster. Use the [Kubernetes steps](https://kubernetes.io/docs/tasks/administer-cluster/encrypt-data/) or the control of your cloud provider.

## Which Secrets can have an external source

You make these Secrets, so an external source can own their values:

| Secret | The process that reads it | After a change of the value |
|---|---|---|
| A Secret that the pod template of an App, an Agent or a Workspace names | The pod | See [Rotate a value](#rotate-a-value). |
| The upstream provider keys, `gateway.bundled.litellm.extraEnvFromSecrets` | The bundled LiteLLM | Restart LiteLLM: `kubectl rollout restart deployment/<fullname>-litellm`. |
| The gateway master key, `gateway.masterKeySecret` | The controller, the bundled LiteLLM and a [spend API](spend-api.md) that you run, each one at its start | Do not rotate it with these steps. The test does not examine a change of the master key. |
| The database password of the bundled gateway, `gateway.bundled.postgres.passwordSecret` | LiteLLM at its start, and the bundled PostgreSQL only at the first start with an empty volume | Do not rotate it with these steps. A new value in the Secret does not change the password in the database. |
| The signing key of the model files, `modelFiles.signingKeySecret` | The model file server, at its start | Give the new public key to each client, but do not use it yet. Then restart the server: `kubectl rollout restart deployment/<fullname>-model-files`. When no old pod runs, change each client to the new key. A client has one public key. Thus, from the restart of the server to the change of the client, the client refuses each manifest. It accepts no wrong file in this time ([downloadable model files](gateway.md#downloadable-model-files)). |
| The certificate of the conversion webhook, `conversion.tls.existingSecret` | The conversion webhook, again after each change of the file | No restart is necessary for a certificate of the same CA. The CA is also in `conversion.tls.caBundle`. cert-manager is the better owner of this Secret. |

Koodam makes these Secrets itself. Do not give them an external source:

| Secret | Contents |
|---|---|
| `kd-<agent>`, `kd-<version>` and `<workspace>-gateway` | The gateway key of an Agent run, an AppVersion or a Workspace |
| The other Secrets with the prefix `kd-` | Each one belongs to one AppVersion, for example the seed of the tenant token |
| `kt-<workspace>` | The test key of a Workspace |
| `<workspace>-ssh-host` | The SSH host key of a Workspace |
| `koodam-login` | The shared login of the harnesses, from `koodam login` |

The controller makes the gateway keys at the gateway and blocks them there. A value from a different source is not a key of the gateway. If a Secret with the name of a new version exists and does not belong to that version, the version gets no key. A pod template cannot name these Secrets. Thus do not use these names for the Secret that the operator writes ([Secrets in the pod template](workspaces.md#secrets-in-the-pod-template)).

## Install the operator for one namespace

By default, External Secrets Operator can read and write the Secrets of each namespace. With the values below, its Role is in one namespace only.

1. Make the namespace of the App: `kubectl create namespace library`.
2. Write the values. [operator-values.yaml](../test/e2e/testdata/external-secrets/operator-values.yaml) is the file of the test:

   ```yaml
   scopedRBAC: true
   processClusterExternalSecret: false
   processClusterStore: false
   processClusterPushSecret: false
   processClusterGenerator: false
   processPushSecret: false
   crds:
     createClusterExternalSecret: false
     createClusterSecretStore: false
     createClusterPushSecret: false
     createClusterGenerator: false
     createPushSecret: false
   rbac:
     serviceAccountTokenCreate: false
   webhook:
     create: false
   certController:
     create: false
   ```

   A provider that signs in with a ServiceAccount token needs the permission that `rbac.serviceAccountTokenCreate: false` removes. Then give the operator a Role for that one ServiceAccount.

3. Install the operator:

   ```sh
   helm upgrade --install external-secrets \
     oci://ghcr.io/external-secrets/charts/external-secrets --version 2.15.0 \
     -n external-secrets --create-namespace \
     -f operator-values.yaml --set scopedNamespace=library --wait
   ```

## Connect the source

1. Make a `SecretStore` in the namespace of the App. It has the address of the source, and it names the Secret with the credential for the source. The provider depends on your secret manager. The operator has [a page for each provider](https://external-secrets.io/latest/provider/aws-secrets-manager/).

   The test uses the `webhook` provider, with a small server in the cluster as the source:

   ```yaml
   apiVersion: external-secrets.io/v1
   kind: SecretStore
   metadata:
     name: library
   spec:
     provider:
       webhook:
         url: "http://library-store.library-store.svc.cluster.local:8080/v1/{{ .remoteRef.key }}"
         timeout: 5s
         headers:
           Authorization: "Bearer {{ .auth.token }}"
         secrets:
         - name: auth
           secretRef:
             name: library-store-token
         result:
           jsonPath: "$.value"
   ```

   The `webhook` provider reads the credential only if its Secret has the label `external-secrets.io/type: webhook`.

   > **Caution:** The test uses HTTP between two pods of a test cluster. For a real source, use HTTPS and check the certificate. Else a person on the network can read the credential and the values.

2. Make the `ExternalSecret`. The operator then writes the Secret `library-db` with the key `url`:

   ```yaml
   apiVersion: external-secrets.io/v1
   kind: ExternalSecret
   metadata:
     name: library-db
   spec:
     refreshInterval: 5m
     secretStoreRef:
       kind: SecretStore
       name: library
     target:
       name: library-db
       creationPolicy: Owner
       deletionPolicy: Retain
     data:
     - secretKey: url
       remoteRef:
         key: library-db
   ```

   Keep `deletionPolicy: Retain`. With `Delete`, the operator deletes the Secret if the value is not in the source.

3. Apply the two files, and wait for the first value:

   ```sh
   kubectl apply -n library -f secret-store.yaml -f external-secret.yaml
   kubectl wait -n library externalsecret/library-db --for=condition=Ready --timeout=2m
   ```

4. Name the Secret in the AppVersion. The App can read it as a variable or as a file:

   ```yaml
   env:
   - name: DATABASE_URL
     valueFrom:
       secretKeyRef:
         name: library-db
         key: url
   ```

If the version starts before the first value, its pod waits for the Secret. The pod starts after the operator writes it.

## Rotate a value

A new value in the source gets to the Secret at the next refresh. It does not start the pods again. What a running App reads depends on the pod template:

| The App reads | After the Secret changes |
|---|---|
| A variable from `secretKeyRef` or `envFrom` | The pod keeps the old value until it stops. |
| A file of a Secret volume | The kubelet changes the file after some time. An App that reads the file for each new connection uses the new value with no new pod. |
| A file of a Secret volume with `subPath` | The file does not change until the pod stops. |

The steps below are for a variable. They make a new version, so the traffic moves with the [weights](apps.md#endpoints-and-weights). The database has two login roles, `librarian_a` and `librarian_b`, with the same rights. The App uses one of them, and the rotation moves it to the other one. Thus the old value stays correct until the last pod of the old version stops.

1. Start a pod that keeps the old value. Step 7 uses it for the proof. If the namespace limits the egress, the pod also needs the path to the database:

   ```yaml
   apiVersion: v1
   kind: Pod
   metadata:
     name: old-value
     namespace: library
   spec:
     containers:
     - name: psql
       image: postgres:16-alpine
       command: [sleep, "86400"]
       env:
       - name: DATABASE_URL
         valueFrom:
           secretKeyRef:
             name: library-db
             key: url
   ```

2. Give the second role a new password in the database. The command `\password librarian_b` of `psql` asks for it and does not put it in the shell history.
3. Write the connection string of `librarian_b` into the external source. Then tell the operator to read it now, or wait for the refresh interval:

   ```sh
   kubectl annotate -n library externalsecret library-db force-sync="$(date +%s)" --overwrite
   ```

   The `resourceVersion` of the Secret changes when the operator writes the new value. This command does not show the value:

   ```sh
   kubectl get secret -n library library-db -o jsonpath='{.metadata.resourceVersion}{"\n"}'
   ```

   If it does not change, stop here, and read the condition `Ready` of the ExternalSecret. A new version would start with the old value.

4. Make a new version with the same template. Move the weight to it, and retire the old version. [Rotate the gateway key](apps.md#rotate-the-gateway-key) has the commands.
5. Wait for the end of the drain time. The old version then has no pods.
6. Remove the old password, and close the connections that are open with it. A change of a password does not close an open connection:

   ```sql
   ALTER ROLE librarian_a PASSWORD NULL;
   SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'librarian_a';
   ```

7. Prove that the old value does not work. The command must fail with `password authentication failed for user "librarian_a"`. A different error, for example a timeout, is not a proof:

   ```sh
   kubectl exec -n library old-value -- sh -c 'psql "$DATABASE_URL" -c "SELECT 1"'
   ```

8. Delete the pod `old-value`. The next rotation gives a new password to `librarian_a`.

If a pod of the old version stops between steps 3 and 6, its replacement reads the new value. This is correct, because the two values work in that time.

With one role only, the old password stops at the moment of the change. The running pods then cannot open a new connection until the new version has the traffic.

If a person knows the old value who must not know it, do not wait for the drain time. Do step 6 first. The old version then loses its database.

## When the source does not answer

| | While the source does not answer |
|---|---|
| The ExternalSecret | `Ready=False` with the reason `SecretSyncedError`, after the next refresh. Before that, it stays `Ready=True`, so a failure can stay hidden for the time of `refreshInterval` |
| The SecretStore | The operator examines it each 5 minutes by default. If the source does not answer at that time, it gets `Ready=False` |
| The Secret | It keeps the last value |
| The pods that run | They continue |
| A new pod, a restart or a new version | It starts with the last value |
| A rotation | It stops. The new value does not get to the cluster |
| A new ExternalSecret | It makes no Secret. A pod that names the Secret does not start |
| A Secret that a person deletes | The operator cannot write it again. The pods that run continue, and a new pod does not start |

After the source answers, the operator writes the Secret again. It tries again by itself, and the time between two tries increases. The annotation of step 3 of the rotation makes it try immediately. If the SecretStore has `Ready=False`, the operator does not read the source for an ExternalSecret. Then annotate the SecretStore first, and wait until it is ready:

```sh
kubectl annotate -n library secretstore library force-sync="$(date +%s)" --overwrite
kubectl wait -n library secretstore/library --for=condition=Ready --timeout=1m
```

Koodam does not show this failure, because it does not read the ExternalSecret. Monitor the condition `Ready` of each ExternalSecret:

```sh
kubectl get externalsecret -n library
```

## Limits

- The Secret is in the cluster as a normal Secret. Each person who can read Secrets in the namespace, or who can make a pod there, can read the value. The external source does not change that.
- A person who can make an ExternalSecret in the namespace and read Secrets there can read each value that the credential of the SecretStore can read. Thus give the credential only the values of this App. If you install the operator for the full cluster, its chart adds the permission for an ExternalSecret to the Kubernetes roles `edit` and `admin` by default. With the values of this page, it does not.
- The operator can read and write each Secret in the namespace `library`. This includes the gateway keys that koodam keeps there. Control who can change the operator.
- The credential for the source is also a Secret in the cluster. If your provider can sign in with the identity of a workload, use that and store no credential.
- The test uses the `webhook` provider and a test server only. It does not examine a cloud provider or a secret manager product.
- External Secrets Operator supports only its current minor version. Read its release notes before an upgrade.

## The evidence

The kind test `External Secrets` in `test/e2e/external_secret_test.go` does these steps with the manifests in `test/e2e/testdata/external-secrets/`. The source is a small server in the cluster that needs a token. The test checks that:

- the operator writes the Secret from the source, and the App connects to PostgreSQL with it;
- after a rotation, a running pod reads the new value from the file and keeps the old value in its variable;
- the new version connects with the new role, and the old password fails with an authentication error after its removal;
- with no source, the Secret keeps the last value, the App continues, and a new pod starts with the last value;
- with no source and no Secret, a new pod does not start. After the source answers, the operator writes the Secret and the pod starts;
- the passwords and the token are not in the logs of the operator and of the controller, in the events, or in the status of the objects.

The test runs the steps with no Gateway, so it does not move a weight.
