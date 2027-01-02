# The gateway model

Release: v0.8.0.

Koodam has 2 ways to run an agent:

- **Gateway.** The harness calls the models through a LiteLLM gateway. Koodam makes a gateway key for each run.
- **Subscription login.** The harness uses the login of a person, for example a Claude or a ChatGPT plan. This is the easy start, because it needs no gateway. [profiles.md](profiles.md) has the login.

This guide tells why to use the gateway and how to configure it.

## Why use the gateway

The gateway key of a run gives you 3 things that a subscription login does not give:

- **A budget.** The key permits one model and stops at the `budget` of the Agent. After the budget, the gateway refuses the calls of the run.
- **A revoke.** The key expires after `deadlineSeconds` plus a grace period. When the Job ends, or when you delete the Agent, the controller blocks the key before it deletes anything. A finalizer keeps the Agent until the block is done.
- **The real spend.** After the revoke, the controller reads the spend, the calls and the tokens of the key from the gateway. It writes them to the Agent status. `koodam spend` and `kubectl get agents` show them.

The key value is never in the status, in an event or in a log. The status has the key alias and the SHA-256 hash of the key. The gateway refuses the hash for model calls, so the hash is not a credential.

If a run ends with no gateway spend in the status, `koodam get`, `koodam spend` and `koodam run --wait` show a note with a link to this guide.

For a Workspace with a subscription login, `koodam usage WORKSPACE` shows a projected API cost from the session files of the harnesses. It is the API price of the tokens. It is not a bill, and it gives no budget and no revoke.

The projected cost has 2 limits:

- The cache write price is the 5-minute price of LiteLLM. The price tiers above 200k tokens are not used.
- If a Codex session file has more than 1 model, all the tokens of the file go to the last model.

For a Workspace with a gateway key, the controller writes the gateway usage to the status. Read it with `kubectl get workspace NAME -o jsonpath='{.status.usage}'`.

## Install the chart with a gateway

The chart has 2 gateway modes. [charts/koodam/README.md](../charts/koodam/README.md) has all the steps and values.

- `bundled`: the chart also installs LiteLLM and PostgreSQL. Use `values-bundled.yaml`.
- `existing`: the controller uses a LiteLLM gateway that you install. Set `gateway.url`. LiteLLM must have a database, because the controller makes keys and reads the spend.

For the 2 modes, make the Secret with the LiteLLM master key first. The command makes a random key and gives it to `kubectl` on stdin. Thus the key is not in your shell history, and no key file stays on the disk:

```sh
kubectl create namespace koodam-system
printf 'sk-%s' "$(openssl rand -hex 32)" | kubectl -n koodam-system \
  create secret generic koodam-gateway --from-file=master-key=/dev/stdin
```

Do not use `echo` for the key. `echo` adds a newline at the end, and the newline goes into the Secret. Then LiteLLM refuses each key with `401 token_not_found_in_db`.

Then install the chart:

```sh
VERSION=0.8.0
helm install koodam oci://ghcr.io/mohanraj00/charts/koodam --version "$VERSION" -n koodam-system \
  -f "https://raw.githubusercontent.com/mohanraj00/koodam/v$VERSION/charts/koodam/values-bundled.yaml"
```

With the bundled gateway, the LiteLLM pod waits for PostgreSQL before LiteLLM starts. Its init container `wait-for-postgres` runs `pg_isready` on the PostgreSQL Service until the server accepts TCP connections. The first init of PostgreSQL uses a temporary server with no TCP port, so the LiteLLM migration does not start during that init. While the pod waits, its status is `Init:0/1`, and the log of `wait-for-postgres` shows each attempt.

### The network access to the bundled gateway

The chart gives the bundled gateway and its database a NetworkPolicy each. The namespace of the release must be on a network plugin that enforces NetworkPolicy.

| Pod | Sources that can connect |
|---|---|
| LiteLLM, port 4000 | The controller. A spend API in the namespace of the release with the label `app.kubernetes.io/component: spend-api`. With the egress proxy, the proxy. With no egress proxy, each pod with the label `koodam.dev/agent` or `koodam.dev/workspace`, and with `koodam.dev/app` if `apps.enabled` is `true`. |
| PostgreSQL, port 5432 | LiteLLM |

If a different client in the cluster uses the gateway, for example a tool of your team or a metrics server, name it in `gateway.bundled.networkPolicy.extraFrom`:

```yaml
gateway:
  bundled:
    networkPolicy:
      extraFrom:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: my-tools
```

With the egress proxy, do not name a namespace with Agents, Workspaces or Apps there. Their pods must call the gateway through the proxy.

`kubectl port-forward` to the two pods continues to work on kind. The policies have no source for a node. If your network plugin applies a policy to the probes of the kubelet, the LiteLLM pod does not get ready. Then add an `ipBlock` with the addresses of the nodes to `extraFrom`.

The policies do not change the access to an existing gateway. You control that access.

### The existing gateway

For an existing gateway, do not use `values-bundled.yaml`. Use `--set gateway.url=<address>`. If the agent pods use a different address to get to the gateway, set `gateway.agentUrl` also.

## Configure the models

The `model` of an Agent is a model name in the LiteLLM config. The key permits only this model. To permit more than one model, use `models` and not `model`. `models` is a list of model names. The key permits each model of the list, and the gateway refuses a call to a different model. The first model of the list is the model of the harness. The list keeps its order: an apply replaces the full list. A model name can be in the list only one time.

- With the bundled gateway, add your models to `gateway.bundled.litellm.modelList`. This value is the LiteLLM `model_list`. An item can also have a `zone`: [zones.md](zones.md) tells how an install refuses a route of a different zone (`RouteOutOfZone`). An item can also have the registry keys of [The model registry](#the-model-registry).
- With an existing gateway, add the model to the LiteLLM config of that gateway. To pin, limit or retire a model, set `gateway.models` ([The model registry](#the-model-registry)).

If the model name is not in the LiteLLM config, the gateway refuses the calls.

### The model registry

The registry pins the provider version of a model name, limits a model to some namespaces, and retires a model. [model-registry.md](model-registry.md) has the design.

A registry item has these Koodam keys:

| Key | Meaning |
| --- | --- |
| `version` | The exact provider model id. In the bundled mode, it must be equal to `litellm_params.model`. |
| `namespaces` | The namespaces that can use the model. No list means each namespace of the install. |
| `retireAfter` | An RFC 3339 time, for example `2026-12-01T00:00:00Z`. From this time, no key can use the model. |
| `download` | A file that clients can download and run locally: `digest`, `size`, `format` and `license`. See [Downloadable model files](#downloadable-model-files). |

- **Bundled gateway.** Set the keys on the items of `gateway.bundled.litellm.modelList`. The chart removes them from the route list.
- **Existing gateway.** Set `gateway.models`. Each item has `model_name` and `version`, and can have `namespaces`, `retireAfter` and `download`. `gateway.models` gives no route: configure the routes in your gateway.

```yaml
gateway:
  bundled:
    litellm:
      modelList:
      - model_name: small
        version: provider/small-2026-01
        namespaces: [team-a]
        retireAfter: "2026-12-01T00:00:00Z"
        litellm_params:
          model: provider/small-2026-01
          api_key: os.environ/PROVIDER_API_KEY
```

The chart refuses these values:

- an item with `namespaces`, `retireAfter` or `download` and no `version`;
- a `download` key with a missing key, an unknown key or a value that is not valid;
- an item with a `litellm_params.model` that is not equal to its `version`;
- 2 items of one model name with different registry keys;
- `gateway.models` in the bundled mode.

The chart renders the registry in the ConfigMap `<fullname>-model-registry`. The controller reads it at its start, and a registry change starts the controller again. A change of the registry is a chart change, so `helm diff` shows it. A model name that is not in the registry is permitted in each namespace.

#### The refusals

Before the controller makes a key for an Agent, a Workspace, a TestKey or an AppVersion, it examines each model of the object. If a model is not permitted in the namespace of the object, or if the model is retired, the controller makes no key. It writes one of these condition reasons:

| Reason | Cause |
| --- | --- |
| `ModelNotPermitted` | The namespace of the object is not in the `namespaces` of the model. |
| `ModelRetired` | The `retireAfter` time of the model is past. |

If a model has the 2 causes, the reason is `ModelNotPermitted`. The result for each kind:

| Kind | Result |
| --- | --- |
| Agent | The phase is `Failed`. The condition `Provisioned` has the reason. |
| Workspace | The phase is `Failed`. The conditions `GatewayKey` and `Ready` have the reason. |
| TestKey | The condition `Active` is `False` with the reason. |
| AppVersion | The condition `GatewayKey` is `False` with the reason. The version gets no key until its template or the registry changes. |

A TestKey also gets `ModelNotPermitted` for a model that is not in the gateway of its Workspace.

#### A live key at the retirement time

The controller examines each object with a live key again at the next `retireAfter` of its models. Then it removes the retired model from the key with the gateway call `/key/update`. A Workspace and an AppVersion send the change in the renew of their key. The pod keeps the model names in its environment, and the gateway refuses a call for the removed model.

If no model of the key stays, the controller revokes the key, because the gateway reads an empty models list as each model:

- An Agent run stops. The condition `Revoked` has the reason `ModelRetired`.
- A Workspace gets the phase `Failed`, and the controller revokes its key.
- A TestKey gets its revoke.
- An AppVersion gets its revoke with the reason `ModelRetired`. This revoke is terminal.

The same rules apply to a model that a registry change removes from a namespace. The controller examines each object at its start.

#### Downloadable model files

Some clients run a small model locally, for example a laptop with no network. The `download` key of a registry item names the file of the model. The model file server serves the file by its digest, and a manifest of the files for each namespace, signed with your key. The reference client `koodam model fetch` checks the signature, the size and the digest before it uses the file.

| `download` key | Meaning |
| --- | --- |
| `digest` | The SHA-256 digest of the file: `sha256:` and 64 lowercase hex digits. |
| `size` | The size of the file in bytes, an integer. |
| `format` | The runtime format, for example `gguf`: 1 to 32 lowercase letters, digits, `.`, `_` or `-`. |
| `license` | The SPDX identifier of the license of the file, for example `Apache-2.0`. |

```yaml
gateway:
  bundled:
    litellm:
      modelList:
      - model_name: small-local
        version: local/small-2026-01
        download:
          digest: sha256:<64 hex digits>
          size: 2147483648
          format: gguf
          license: Apache-2.0
        litellm_params:
          model: local/small-2026-01
modelFiles:
  enabled: true
  signingKeySecret:
    name: model-signing
  volume:
    persistentVolumeClaim:
      claimName: model-files
```

Do these steps before the install:

1. Make an Ed25519 key, for example with `openssl genpkey -algorithm ed25519 -out signing-key.pem`. Keep the private key out of the release values.
2. Put the key in a Secret in the release namespace, with the key `signing-key.pem`. The chart does not make or read this Secret.
3. Give the public key to the clients, for example with `openssl pkey -in signing-key.pem -pubout`. A client must get the public key from you, not from the server.
4. Put each file on the volume at `sha256/<hex digest>`. The server mounts the volume read-only.

The server has these routes:

| Route | Result |
| --- | --- |
| `GET /v1/namespaces/<namespace>/manifest` | The signed manifest of the namespace. |
| `GET /v1/files/sha256/<hex digest>` | The file. The route supports HTTP ranges. |

The manifest has each item with a `download` key that the namespace can use and that is not retired. It has the namespace, the issue time and the expiry time. The manifest expires after `modelFiles.manifestValidity` (default 24h), or at the first `retireAfter` of its items if that is earlier. Thus a client cannot use an old manifest after a retirement. The file route gives 404 for a retired item, and 503 with the reason `file_not_ready` for a file that is missing or that has a different size.

The server has no ServiceAccount token, no Kubernetes access and no gateway key. The routes have no caller check. Each client that can connect to the Service can get each manifest and each file that is not retired. If a file is not for each caller, put your own access control in front of the Service.

The client gets the manifest and the file, and it changes the output file only after each check passes:

```sh
koodam model fetch small-local -n team-a --server https://models.example --public-key public.pem --out small.gguf
```

With `--mirror <address>`, the client downloads the file from `<address>/sha256/<hex digest>`, and it still checks the manifest of the server. The client adds each route to the path of the `--server` or `--mirror` address and keeps the query of that address, for example `?token=<value>`. If a check fails, the client keeps the old file and gives one of these reasons:

| Reason | Cause |
| --- | --- |
| `download_failed` | The manifest or the file download failed. |
| `manifest_invalid` | The manifest is not a valid manifest, or its issue time is more than 5 minutes in the future. |
| `signature_invalid` | The signature does not agree with the public key. |
| `manifest_expired` | The manifest expired. |
| `namespace_mismatch` | The manifest is for a different namespace. |
| `model_not_found` | The manifest has no file for the model, or the model is retired. |
| `size_mismatch` | The file size is not the manifest size. |
| `digest_mismatch` | The file digest is not the manifest digest. |

### An embedding model

An embedding model changes a text into a vector. A run or an App calls it on the route `/v1/embeddings` of the gateway. The key, the budget, the spend and the tenant limit apply to this call as they apply to a chat call.

Add a route with an input price:

```yaml
gateway:
  bundled:
    litellm:
      modelList:
      - model_name: catalog-embeddings
        version: openai/example-embeddings-2026-01
        litellm_params:
          model: openai/example-embeddings-2026-01
          api_base: https://models.example/v1
          api_key: os.environ/EMBEDDINGS_API_KEY
          input_cost_per_token: "0.00000002"
```

- `version` is the registry key. It must be equal to `litellm_params.model`. Two embedding models give vectors that you cannot compare. If you change the version, use a new `model_name` and embed all the texts again.
- `input_cost_per_token` is the price of 1 input token, in the currency of your budgets. An embedding call has no output tokens, so the item needs no output price. Write the price as a string, so that Helm keeps the number format.
- `api_base` is for a server with an OpenAI-compatible API. [Upstream keys for the bundled gateway](#upstream-keys-for-the-bundled-gateway) has the steps for `api_key`.

Then permit the model in the key. For example, a search App for a book catalog embeds the text of each book one time, and then it embeds each question of a reader:

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: AppVersion
metadata:
  name: catalog-v1
spec:
  appRef:
    name: catalog
  budgetPerDay: "2"
  template:
    models: [chat, catalog-embeddings]
    podTemplate:
      spec:
        containers:
        - name: app
          image: registry.example.com/catalog:v1
          ports:
          - name: http
            containerPort: 8080
```

An Agent has the same list in `spec.models`. The first model is the model of the harness, so put the chat model first.

The address of the call depends on the kind:

| Kind | Address | Key |
| --- | --- | --- |
| AppVersion | `$KOODAM_GATEWAY_URL/v1/embeddings` | The file `$KOODAM_GATEWAY_KEY_FILE` |
| Agent | `$OPENAI_BASE_URL/embeddings` | `$OPENAI_API_KEY` |

This command makes a call from an Agent pod:

```sh
curl -sS "$OPENAI_BASE_URL/embeddings" -H "Authorization: Bearer $OPENAI_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"catalog-embeddings","input":["a tale of two quiet rivers"]}'
```

The vector is in `data[0].embedding` of the answer. With a tenant claim, an App must also send the header `Koodam-Tenant-Token` ([tenants.md](tenants.md#the-tenant-token)).

#### The controls of an embedding call

| Control | Result |
| --- | --- |
| The spend | The input tokens times the input price. For an Agent, it is in `status.usage`, with zero output tokens. For a tenant of an App, it is in the status of the `TenantQuota`. |
| The budget of the key | After the spend is at the `budget` of the Agent or the `budgetPerDay` of the AppVersion, the gateway refuses the next call with the status 422 and the error type `budget_exceeded`. |
| The spend limit of a tenant | The gateway refuses the next call of the tenant with the same status and error type. A different tenant of the App can continue. |
| The models of the key | If the key does not permit the model, the gateway refuses the call with the status 403 and the error type `key_model_access_denied`. |
| The egress span | With the egress proxy, each call has a span of the kind `llm` with the path `/llm/v1/embeddings` ([egress-spans.md](egress-spans.md)). |

The status 422 is from the LiteLLM version of the chart. A different version can give a different status, so read the error type in `error.type` of the answer.

Make a plan for a refusal. For example, when the catalog App gets `budget_exceeded`, it uses its word search until the next day.

The test `test/e2e/embedding_test.go` covers these controls with a fake embedding server and the LiteLLM version of the chart.

#### The limits of an embedding call

- The spend comes from the token count in the `usage` of the model server. If the server gives no `usage`, do not rely on the budget.
- Without an input price, the spend can stay at zero, and then no budget stops the calls. Set the price also for a model on your own server.
- The last call before a refusal can go above the budget. One call can have a list of many texts, so its cost can be large. To keep the overspend small, send short lists.
- An AppVersion has no usage in its status. Without a tenant claim, read the spend of its key in the gateway.
- The status of a `TenantQuota` shows the spend with 6 decimal places. A small embedding spend can show as `0`. The gateway applies the limit to the exact spend.
- The [gateway guard](gateway-guard.md) does not examine the texts of an embedding call.

### Upstream keys for the bundled gateway

A real model needs an upstream key, for example `ANTHROPIC_API_KEY`. Put the key in a Secret that you make. `read -rs` reads the key and does not show it. Type or paste the key, then push Enter:

```sh
read -rs KEY
printf %s "$KEY" | kubectl -n koodam-system create secret generic upstream-keys --from-file=anthropic=/dev/stdin
unset KEY
```

The key goes to `kubectl` on stdin. Thus the key is not in the shell history or the process list. Do not use `--from-literal` for a key, because the key then goes into the shell history and the process list.

Then give the key to LiteLLM with `extraEnvFromSecrets`, and refer to the env variable in `modelList`:

```yaml
gateway:
  bundled:
    litellm:
      extraEnvFromSecrets:
      - name: ANTHROPIC_API_KEY
        secretName: upstream-keys
        secretKey: anthropic
      modelList:
      - model_name: claude
        litellm_params:
          model: anthropic/claude-sonnet-4-5
          api_key: os.environ/ANTHROPIC_API_KEY
```

The chart renders each item as an env variable with `secretKeyRef`. Thus the key value is not in the values, the ConfigMap or the Helm release.

Do not put a key value in `modelList`. Helm writes `modelList` into a ConfigMap and the release values.

Each item of `extraEnvFromSecrets` needs `name`, `secretName` and `secretKey`. The `name` must not be a variable of [the settings that can store a body](records.md#the-settings-that-can-store-a-body). The `name` must not be `LITELLM_MASTER_KEY`, `POSTGRES_PASSWORD`, `DATABASE_URL` or a variable of Koodam that starts with `KOODAM_`, because the chart sets these variables. If you change a key in the Secret, restart LiteLLM with `kubectl rollout restart deployment/<fullname>-litellm`.

### A provider key of the caller

State: in `main` ([#667](https://github.com/mohanraj00/koodam/issues/667)). No release has this function.

An App can send the provider key of its caller with one model call. Koodam uses the key for this call only. This function is only for the bundled gateway and for the key of an AppVersion. The key of an Agent run or of a Workspace cannot use it.

The operator names each provider with one URL, and permits the function for each model route:

```yaml
gateway:
  bundled:
    callerKeys:
      providers:
        - name: openai
          api: openai
          url: https://api.openai.com/v1
      routes:
        - model: assistant
          provider: openai
```

`api` is `openai` or `anthropic`. It selects the header that has the key.

The App sends the header `Koodam-Provider-Key: <provider> <key>` with the model call. The provider name must be the provider of the route. The path must be `/v1/chat/completions`, `/v1/responses`, `/v1/embeddings` or `/v1/messages`. A call with no such header uses the key of the operator.

#### The path of the key

1. The egress proxy examines the source pod and the gateway key of the call, as for each model call. `AppKeyOutOfPod` and `KeyScanLimit` still apply.
2. The proxy removes the header. It seals the key with the public key of the relay (HPKE, RFC 9180). The sealed value is only for this provider name, and it has an expiry time.
3. The gateway gets only the sealed value and the provider name. A hook of the gateway examines if the route permits this provider. Then the gateway sends the call to a second model entry for the route, `caller/<model>`. This entry has the address of the relay and no operator key. A client cannot ask for this entry by its name.
4. The relay opens the value, sends the call to the provider with the key, and then drops the key. It accepts each sealed value one time.

The relay makes its private key in memory when it starts. The private key is not in a Secret or on a disk. The relay has one replica, so that the check for a second use is complete. After a restart, the relay cannot open an old sealed value, and the client must send the call again.

If a sealed value is missing, old, used or not correct, the relay refuses the call. It never uses the key of the operator in its place.

#### The refusals of a caller key

| Reason | Condition |
|---|---|
| `CallerKeyNotAllowed` | The route has no `callerKeys` entry, the path is a different one, or the pod is not a pod of an App. |
| `CallerKeyProviderMismatch` | The provider in the header is not the provider of the route. |
| `CallerKeyInvalid` | The header has no provider or no key, occurs more than one time, or is too long. |
| `CallerKeyRelayDown` | The egress proxy cannot get the public key of the relay. |
| `CallerKeySealRefused` | The relay cannot accept the sealed value. |
| `CallerKeyProviderRefused` | The provider refused the key. |
| `CallerKeyProviderLimited` | The provider has a limit for the key. |
| `CallerKeyProviderFailed` | The provider gave a different error. |

The relay does not send the error text of the provider, because this text can contain a part of the key. It gives each provider error to the gateway as HTTP 400 with the reason. With a status such as 401, the gateway stops the route for all callers for a time. One bad key would then refuse the calls of other callers.

#### The usage record and the limits

- The egress span of a call with a caller key has `keySource` with the value `caller`, and the provider name. The spend record of the gateway has the model entry `caller/<model>`. They have no key value and no hash of a key.
- A call with a caller key adds its requests and tokens to the usage of the tenant. It adds no spend to the tenant or to the gateway key, because the owner of the caller key pays the provider. The rate limits still apply.

#### The limits of this design

- The key is in the memory of the App, of the egress proxy and of the relay during the call. The programs keep no copy after the call, but the Go runtime can keep the old bytes in memory until it uses that memory again.
- The path from the App pod to the egress proxy uses HTTP in the cluster, as each model call does.
- A person who controls the egress proxy or the relay can read the keys of the calls at that time.

## Write the Agent

Set the model, the budget and the deadline in the Agent:

```yaml
apiVersion: core.koodam.dev/v1beta1
kind: Agent
metadata:
  name: fix-tests
spec:
  image: ghcr.io/example/coding-agent:latest
  command: ["sh", "/opt/tasks/run.sh"]
  model: local-agent
  budget: "2"
  deadlineSeconds: 900
  harness:
    name: claude-code   # or codex
```

The `budget` is in the currency of the gateway price table. The default `deadlineSeconds` is 900. The chart value `keyGrace` sets the grace period for the key TTL.

## What the pod gets

The controller puts the key and the gateway address in a Secret for the run. The pod gets them as env:

- **Claude Code:** `ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN` and `ANTHROPIC_MODEL`. The other Claude Code model variables also get the Agent `model`, so that each call uses the model that the key permits.
- **Codex:** `OPENAI_API_KEY`, and a Codex config with a model provider for the gateway. Codex does not read `OPENAI_BASE_URL`, so the config sets the address.

You do not set these variables in the Agent `env`.

## Read the spend

```sh
koodam run -f agent.yaml --wait   # at the end: the phase and the spend
koodam spend fix-tests            # budget, spend, calls and tokens
kubectl get agents                # the spend column
```

The gateway key has the harness and the `user` of the Agent in its metadata. Thus you can group the spend in LiteLLM by harness or by user.

To show the Agent gateway usage for each cost group in a namespace:

```sh
koodam usage --by cost-group -n dev-sample
```

The command lists Agents with your kubeconfig. With no `-n`, it uses the namespace of the current context. It takes no WORKSPACE argument and uses no SSH. The group is `status.costGroup`, saved when the controller made the key from the label `koodam.dev/cost-group`. A later label change does not change the group. [profiles.md](profiles.md) has the permitted cost groups of a Profile.

For the tenants of the Apps, `koodam usage --by tenant -n NAMESPACE` shows the requests and the spend of each tenant in the current period. [tenants.md](tenants.md) has the rules.

Each cost group shows the runs, calls, failed calls, input tokens, output tokens and spend, with `source: gateway`. The spend is the sum of the key spend in `status.usage.spend`, not the sum of the model entries. Groups are in name order, with `(none)` for an empty group last, then a total line. Agents with no usage or with a spend that is not a number are not in the table. Notes on stderr give these counts. The table has no AppVersion, TestKey or Workspace spend. An AppVersion has no usage status.
