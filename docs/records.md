# The records of an App model call

Release: not in a release yet.

An App can send personal text of its users to a model. This page lists each record that Koodam and its bundled gateway write on the path of an App model call: the claim check, the egress proxy, the gateway with its database and its hooks, and the manager. For each record, it says which data the record can have.

**No record of this page has the body of a model request or the body of a model answer, if the model call succeeds.** The text of an error is different. See [The text of an error](#the-text-of-an-error).

A test makes an App model call on kind with a different marker in the request body, the answer, the caller label, the tenant label and the namespace. Then it searches each record of this page. The test fails if a body marker is in a record, or if a label is in a record that this page does not permit. The test reads the permitted labels from the tables below.

The tables show the default records. For selected Apps, the operator can use [protected records](protected-records.md), which have fewer fields. The same test searches them in a second run.

## The records

"yes" means that the record can have the data. The caller and the tenant are the labels of the signed claim ([apps.md](apps.md#the-signed-claim-check)).

### Logs, spans and metrics

| Record | Location | Body | Caller | Tenant | Namespace |
|---|---|---|---|---|---|
| App ingress span | The log of the check pods | no | yes | yes | no |
| Claim check metrics | Port 15079 of the check pods | no | no | no | yes |
| Egress span | The log of the egress proxy | no | no | no | yes |
| Gateway log | The log of the gateway pod | no | no | yes | yes |
| Gateway guard line | The log of the gateway pod | no | no | no | yes |
| Gateway database log | The log of the PostgreSQL pod | no | no | yes | yes |
| Manager log | The log of the manager pod | no | no | yes | yes |
| Manager metrics | Port 8443 of the manager pod | no | no | no | yes |

The [App ingress span](app-ingress-spans.md) and the [egress span](egress-spans.md) have their own contracts. The gateway log has the tenant and the namespace because the manager reads the use of a customer with its ID in the URL ([tenants.md](tenants.md)). The manager log has the tenant because each change of `QuotaExceeded` goes to the log.

### Stores

| Record | Location | Body | Caller | Tenant | Namespace |
|---|---|---|---|---|---|
| Gateway cache | The memory of the gateway pod | no | no | no | no |
| LiteLLM_SpendLogs | The gateway database | no | no | yes | yes |
| LiteLLM_EndUserTable | The gateway database | no | no | yes | yes |
| LiteLLM_DailyEndUserSpend | The gateway database | no | no | yes | yes |
| LiteLLM_VerificationToken | The gateway database | no | no | no | yes |
| LiteLLM_ErrorLogs | The gateway database | no | no | no | no |
| Limits file | A ConfigMap in the namespace of the check pods | no | no | yes | yes |
| TenantQuota | The Kubernetes API | no | no | yes | yes |
| App and AppVersion | The Kubernetes API | no | no | no | yes |
| Events | The Kubernetes API | no | no | no | yes |

The gateway database has more tables. The test searches each table that has a row, and a table that is not in this list must have no marker.

The chart gives the gateway no Redis and no response cache, so the gateway cache is not a store. It stays in the memory of the process, and the test cannot read it. The test result says "no store" for it.

### The record of a caller

State: in `main` ([#666](https://github.com/mohanraj00/koodam/issues/666)). No release has this function. It is off by default.

With `spec.callers` in a `TenantQuota`, these records also have the caller label, for the current period only ([tenants.md](tenants.md#the-record-of-a-caller)):

- the table `koodam.caller_use` in the gateway database, with the count of the requests and the spend;
- `status.callers` of the `TenantQuota`, with the same two values;
- the limits file, with the label of each caller at its limit.

With no `spec.callers`, the tables of this page do not change.

## The settings that can store a body

LiteLLM has settings that keep the body of a model call. The chart does not permit them in the bundled gateway:

| Setting | Effect | What the chart does |
|---|---|---|
| `store_prompts_in_spend_logs` | The spend record gets the request and the answer | Sets it to `false` in the gateway file. That value has priority over a value in the database. |
| `STORE_PROMPTS_IN_SPEND_LOGS` | The same, as an environment variable | Refuses the name in `extraEnvFromSecrets` |
| `LITELLM_LOG`, `DEBUG`, `DETAILED_DEBUG` | The debug log has the request and the answer | Refuses the names |
| `LITELLM_PRINT_STANDARD_LOGGING_PAYLOAD` | The log gets the full log record of each call | Refuses the name |

A person with the master key can add a log callback to the running gateway. Give the master key only to the operator ([T1](threat-model.md#t1-the-master-key-leaks)). With your own gateway (`gateway.mode: existing`), these settings are your task.

## The text of an error

A provider can put a part of the request into its error, and the error is the answer of a model call that failed. The bundled gateway writes the text of a provider error to these records:

- the gateway log;
- the metadata of the spend record of the failed call, in `LiteLLM_SpendLogs`. LiteLLM removes the values of `input`, `messages` and `prompt` from this text, but it does not find each form of a body.

Use a provider that does not repeat the request in its errors, or keep the gateway log and the gateway database in the same protection as the data of the App.

## Use opaque IDs

The caller label, the tenant label and the namespace go into the records of this page. The tenant label and the namespace are also in the gateway customer ID, `<namespace>/<tenant>`. Thus:

- Use an opaque ID in the caller claim, for example a random UUID. Do not use a name, an email address or a phone number.
- Use an opaque ID in the tenant claim and in `spec.tenant` of the `TenantQuota`. Do not use the name of a client.
- Do not put the name of a client in the name of a namespace, an App or a `TenantQuota`.
- Keep the table that connects an ID to a person in the App or in your identity provider.

## Limits

- The text of a provider error can have a part of the request, and the gateway log and the spend record keep it. This is a known limit. See [The text of an error](#the-text-of-an-error).
- The log of the App container is not in this page. The App owns it.
- The log of the Gateway API implementation in front of the App is not in this page. Koodam does not install it, and its access log can have the address of a sender and the path of a request.
- The model provider has the body of each call, and its own rules apply.
- A spend record also has data that the App sends in the headers of the model call, for example the `User-Agent`. Do not put personal data in these headers.
- The test makes one successful call with the Responses API. It does not test each route or each provider.
