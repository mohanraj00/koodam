# The gateway model

Release: v0.7.1.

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
VERSION=0.7.1
helm install koodam oci://ghcr.io/mohanraj00/charts/koodam --version "$VERSION" -n koodam-system \
  -f "https://raw.githubusercontent.com/mohanraj00/koodam/v$VERSION/charts/koodam/values-bundled.yaml"
```

With the bundled gateway, the LiteLLM pod waits for PostgreSQL before LiteLLM starts. Its init container `wait-for-postgres` runs `pg_isready` on the PostgreSQL Service until the server accepts TCP connections. The first init of PostgreSQL uses a temporary server with no TCP port, so the LiteLLM migration does not start during that init. While the pod waits, its status is `Init:0/1`, and the log of `wait-for-postgres` shows each attempt.

For an existing gateway, do not use `values-bundled.yaml`. Use `--set gateway.url=<address>`. If the agent pods use a different address to get to the gateway, set `gateway.agentUrl` also.

## Configure the models

The `model` of an Agent is a model name in the LiteLLM config. The key permits only this model. To permit more than one model, use `models` and not `model`. `models` is a list of model names. The key permits each model of the list, and the gateway refuses a call to a different model. The first model of the list is the model of the harness. The list keeps its order: an apply replaces the full list. A model name can be in the list only one time.

- With the bundled gateway, add your models to `gateway.bundled.litellm.modelList`. This value is the LiteLLM `model_list`. An item can also have a `zone`: [zones.md](zones.md) tells how an install refuses a route of a different zone (`RouteOutOfZone`).
- With an existing gateway, add the model to the LiteLLM config of that gateway.

If the model name is not in the LiteLLM config, the gateway refuses the calls.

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

Each item of `extraEnvFromSecrets` needs `name`, `secretName` and `secretKey`. The `name` must not be `LITELLM_MASTER_KEY`, `POSTGRES_PASSWORD` or `DATABASE_URL`, because the chart sets these variables. If you change a key in the Secret, restart LiteLLM with `kubectl rollout restart deployment/<fullname>-litellm`.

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
