# The koodam CLI

Release: v0.8.0.

`koodam` uses your kubeconfig and your RBAC. These flags apply to each command, as in `kubectl`:

| Flag | Description |
|---|---|
| `-n`, `--namespace` | The namespace. |
| `--context` | The kubeconfig context. |
| `--kubeconfig` | The path to the kubeconfig file. |

`koodam help <command>` shows the full help of a command.

## Agents

| Command | Description |
|---|---|
| `koodam run -f AGENT.yaml` | Create an Agent. |
| `koodam get [NAME]` | Show the phase, the model, the harness, the budget, the spend, the start and end time, and the key alias. |
| `koodam spend [NAME]` | Show the budget and the gateway usage: the spend, the calls, the failed calls and the tokens. |
| `koodam usage --by cost-group` | Show the Agent gateway usage for each cost group in the namespace. |
| `koodam usage --by tenant` | Show the gateway usage of each tenant of the Apps in the namespace. |
| `koodam usage --by caller` | Show the gateway usage of each caller of the tenants with `spec.callers`. |
| `koodam logs NAME` | Show the pod log of the Job of the Agent. |
| `koodam delete NAME` | Delete an Agent. The controller revokes the key before it deletes the Agent. |

The flags:

- `koodam run --wait`: the command does these steps:
  1. It waits for the pod, then shows the pod log.
  2. It waits for the revoke.
  3. It shows the spend.

  `--timeout` is the maximum time of each wait, for the pod and for the revoke. The default is 1 h.
- `koodam logs -f`: the command does these steps:
  1. It waits for the pod.
  2. It streams the log until the pod stops.

  `--timeout` is the maximum time to wait for the pod. The default is 5 min.
- `koodam delete --wait`: the command waits until the controller revokes the key and deletes the Agent. `--timeout` is the maximum time for `--wait`. The default is 5 min.

If the `-n` of `koodam run` does not agree with the namespace in the file, the command stops.

For `koodam logs` and `run --wait`, you need `get` on jobs, `list` on pods and `get` on pods/log in the namespace.

## Workspaces

| Command | Description |
|---|---|
| `koodam ssh setup WORKSPACE` | Configure the SSH connection. `-y` adds the `Include` line with no question. `--max-upload-rate RATE` writes the upload limit of `koodam tunnel` into the host entry. |
| `koodam ssh test WORKSPACE` | Connect and show the versions of `tmux`, `git` and the harnesses. |
| `koodam ssh doctor [WORKSPACE]` | Find the usual faults of the SSH connection. |
| `koodam ssh WORKSPACE` | Connect with SSH and attach to the tmux session `main`. |
| `koodam ssh remove WORKSPACE` | Remove the host entry and the host key. `--key` also removes your public key from the Workspace. |
| `koodam tunnel NAMESPACE/WORKSPACE` | Connect stdin and stdout to port 2222 of the pod. OpenSSH uses it as a `ProxyCommand`. The argument gives the namespace, so the command does not use `-n`. `--max-upload-rate RATE` limits the data from the client to the pod, for a cluster that closes the port-forward at a fast upload ([cloud-test.md](cloud-test.md#the-upload-limit-of-the-port-forward)). `RATE` is in bytes for each second, with an optional suffix `K`, `M` or `G` (powers of 1024), for example `900K`. |
| `koodam usage WORKSPACE` | Show the tokens and the projected API cost of the harness sessions. |

[workspaces.md](workspaces.md) has the steps for these commands. The RBAC:

- `koodam tunnel`: `get` on pods and `create` on pods/portforward in the namespace. It opens no local port.
- `koodam ssh setup` and `koodam ssh remove --key`: `get` and `patch` on workspaces, plus the tunnel verbs.

## Profiles

| Command | Description |
|---|---|
| `koodam login claude-code` | Store a Claude Code token in the Secret `koodam-login`. `--stdin` reads 1 line from stdin. |
| `koodam login codex --stdin` | Read Codex ChatGPT login JSON from stdin and store it under key `codex` in `koodam-login`. |
| `koodam login HARNESS --remove` | Remove the login of the harness. Local Codex login copies stay in Workspace homes. Revoke the login first. Then remove the local copies. |
| `koodam profile push` | Push `CLAUDE.md`, `AGENTS.md` and the skill folders to the ConfigMap `koodam-globals`. The flags are `--claude-md`, `--agents-md`, `--skills`, `--dry-run` and `--force`. |

[profiles.md](profiles.md) has the steps for these commands.

## Traced egress

| Command | Description |
|---|---|
| `koodam trace NAME` | Show the egress spans of the Agent or the Workspace `NAME` from the egress proxy logs, sorted by time. Use `agent/NAME` or `workspace/NAME` to select one kind. A bare `NAME` does not show the spans of an App. |
| `koodam trace app/NAME` | Show the egress spans of all versions of the App `NAME`. |
| `koodam trace NAME --since T --until T` | Show only the spans with `since <= time < until`. `T` is an RFC 3339 time. |
| `koodam trace NAME --json` | Print each span as its JSON line from the proxy log, without change. |
| `koodam trace NAME -f` | Stream the new spans until Ctrl-C. |

`--proxy-namespace` is the namespace of the proxy pods (default `koodam-system`). Your account needs `list` on `pods` and `get` on `pods/log` in that namespace. The command replaces each control character from the log with `?`. [Traced egress](traced-egress.md) tells how to turn on the proxy.

## Model files

| Command | Description |
|---|---|
| `koodam model fetch MODEL --server URL --public-key FILE --out FILE` | Get the signed manifest of the namespace, and download the file of the model. The command checks the manifest signature, the size and the digest. It changes `--out` only after each check passes. If a check fails, it gives a typed reason, for example `digest_mismatch`. `--mirror URL` downloads the file from `URL/sha256/<hex digest>`. The command adds each route to the path of the address and keeps its query, for example `?token=<value>`. See [Downloadable model files](gateway.md#downloadable-model-files). |

## Other

| Command | Description |
|---|---|
| `koodam version` | Show the version of the CLI. |

## The spend and the projected cost

Koodam shows 2 types of cost. They are not the same.

**The gateway spend is the real spend.** The gateway counts the spend of each key. For an Agent, the controller writes it to the status after the revoke.

```sh
koodam spend fix-tests -n dev-sample          # one run
koodam usage --by cost-group -n dev-sample    # the Agent runs, by status.costGroup
koodam usage --by tenant -n shop              # the tenants of the Apps, from each TenantQuota
kubectl get workspace main -n dev-sample -o jsonpath='{.status.usage}'
```

- `--by cost-group` needs `list` on Agents. The columns are `COST-GROUP`, `RUNS`, `CALLS`, `FAILED`, `INPUT`, `OUTPUT`, `SPEND` and `SOURCE`. An empty group shows as `(none)`. The table has only Agent usage.
- `--by tenant` needs `list` on `tenantquotas`. The columns are `TENANT`, `APP`, `REQUESTS`, `SPEND`, `EXCEEDED`, `PERIOD-END` and `SOURCE`. `EXCEEDED` is `unknown` for the reason `RequestCountCapped`, and then `REQUESTS` is a minimum. [tenants.md](tenants.md) has the rules.
- `--by caller` needs `list` on `tenantquotas`. The columns are `TENANT`, `CALLER`, `REQUESTS`, `SPEND`, `EXCEEDED`, `PERIOD-END` and `SOURCE`. The status of a `TenantQuota` has a maximum of 500 callers, those with the highest spend. A note on stderr gives the count of the others. The table has no total. [tenants.md](tenants.md#the-limits-of-a-caller) has the rules.
- A row with no valid usage is not in the table. A note on stderr gives the count. With `--by`, give no WORKSPACE argument.

**The projected cost is not a bill.** A Workspace with a subscription login has no gateway spend. `koodam usage WORKSPACE` shows the API price of the tokens of its sessions:

```sh
koodam usage main -n dev-sample
```

The command runs a fixed script in the pod over the SSH entry of `koodam ssh setup`. The script reads `~/.claude/projects` and `~/.codex/sessions`, and prints only the model names and the token counts, not the text. The CLI multiplies the counts by a pinned subset of the LiteLLM price file ([internal/usage/prices](../internal/usage/prices/README.md)). Each line says `source: subscription`. A model with no price shows `no price`. The projected cost gives no budget and no revoke.

## Errors

| Message | Cause |
|---|---|
| `agent/NAME exists in namespace NS: delete it or use a new name` | `koodam run` with a name in use. |
| `the namespace in FILE (NS) does not agree with -n NS` | `-n` and the file disagree. |
| `the run failed` | `koodam run --wait` ended with the phase `Failed`. |
| `no SSH entry for Workspace NS/NAME: run koodam ssh setup NAME` | `koodam ssh` before the setup. |
| `pod NS/POD is PHASE, not Running` | `koodam tunnel` to a Workspace with no running pod. |
| `the API server denied the port-forward (HTTP 403)` | Your account has no `create` on pods/portforward. |
| `--max-upload-rate must be a number of bytes for each second` | The value of `--max-upload-rate` is not digits with an optional suffix `K`, `M` or `G`. |
| `no egress proxy pod in the namespace NS; set --proxy-namespace` | `koodam trace` found no proxy. |
| `found no global files: use --claude-md, --agents-md or --skills` | `koodam profile push` found nothing to push. |
