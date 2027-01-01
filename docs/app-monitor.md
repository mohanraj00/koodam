# Monitor an App from outside its cluster

An App can answer with HTTP 200 and a wrong result. Its cluster can also stop, and then it sends no alert about that. The example in [examples/app-monitor](../examples/app-monitor) checks one synthetic operation of an App from a different place, and it sends an alert for each failure. It uses only the Python standard library and `kubectl`.

The example is not a part of the Koodam install. You select the computers, the alert service and the policy.

## The parts

| Part | Where it runs | What it does |
|---|---|---|
| `monitor.py probe` | Outside the App cluster | Does the synthetic operation, compares the answer with the expected JSON value, and writes one fixed reason |
| `monitor.py watch` | Outside the App cluster, as a second process | Reads the reason, the metrics of the claim check and the batch snapshot. It opens an incident and sends the alert |
| Two alert routes | Away from the monitor and from each other | Accept the alerts. Each one has its own rule for a monitor that stops |
| `receiver.py` | For a test only | Keeps the alerts of one route in its memory. It sends no message to a person |

If the prober stops, `watch` finds the old result. If `watch` stops, each receiver finds the missing beat. If the cluster stops, the prober and `watch` continue, because they do not run in it.

## The synthetic operation

Give the App an operation with a constant, synthetic answer that does the real work of the App, for example one lookup of a test record. The App answers with a declared status code, for example 503, if a dependency is not available. The operation must change nothing, and its answer must not have data of a user.

Use a token for this purpose only. Give it the smallest access and a short life, and replace its file before the token expires. The monitor reads the file for each request.

## Configure the monitor

Copy [config.example.json](../examples/app-monitor/config.example.json) and change it. Put the configuration, the tokens and the state folder in a place that only the operator can read.

| Key | Meaning |
|---|---|
| `period_seconds`, `confirm` | The time between cycles, and the number of equal cycles before an incident opens or closes |
| `probe` | The URL, the token file, the expected JSON value, the status of a dependency failure and the maximum age of a result |
| `metrics` | The namespace of the check pods, the namespace of the App, the App name, the share of HTTP 5xx answers that gives an alert, the window and the maximum age of a scrape. The window must be longer than that age |
| `batch` | Optional. The snapshot file of [collect.py](batch-runs.md) and its maximum age |
| `routes` | The primary route and the alternate route |
| `acknowledge_seconds`, `max_attempts` | The time to wait for an acknowledgement, and the limit of the messages for one incident |

An address must use HTTPS with a certificate that the monitor can verify. Set `ca_file` for a private certificate authority. Only `127.0.0.1` can use HTTP. The monitor follows no redirect.

`metrics` uses `kubectl` with the identity of the operator. It finds each check pod of the App by the two labels for the namespace and the name of the App, and reads its private metrics through an authenticated port forward ([metrics.md](metrics.md#app-ingress-metrics) has the permissions). The counters have no user, tenant, path or content.

Start the two processes, each with a service manager that starts it again:

```sh
python3 examples/app-monitor/monitor.py probe --config config.json --folder state
python3 examples/app-monitor/monitor.py watch --config config.json --folder state
```

`watch` writes `status.html` in the folder. This page is the private dashboard: it has the state of each signal, the open incidents and the time of the last cycle. Open it on the computer of the monitor, or serve it only on a private address with a login.

## The reasons

| Signal | Reason | Meaning |
|---|---|---|
| `probe` | `wrong_result` | HTTP 200, but the answer is not the expected value |
| `probe` | `dependency_unavailable` | The declared status of a dependency failure |
| `probe` | `http_error` | A different status, also a redirect |
| `probe` | `credential_refused` | HTTP 401 or 403 |
| `probe` | `unreachable` | No complete answer. The cluster or the network can be down |
| `probe` | `probe_stale` | Unknown. The prober gave no new result |
| `metrics` | `app_errors` | The share of HTTP 5xx answers is at the limit or more |
| `metrics` | `claims_refused` | There are requests, but the check accepts no claim |
| `metrics` | `no_samples` | Unknown. No request in the window |
| `metrics` | `metrics_stale` | Unknown. No complete scrape |
| `batch` | `missed_run.<slot>`, `failed_run.<slot>` | One expected batch run did not start, or it failed |
| `batch` | `batch_stale` | Unknown. No new snapshot |
| `monitor` | `beat_missing` | The receiver gives this one. `watch` stopped or cannot connect |

One failure can give two signals. For example, an HTTP 500 after an accepted claim gives `http_error` and `app_errors`. An unknown signal opens its own incident, and it never closes a different incident of the same signal. It also starts the count of the recovery cycles again.

## The alerts

An alert has the version, the incident ID, the App name, the signal, the reason and the time of the first observation. It has no address, token or part of an answer.

An incident has one ID from its start to its end, and each repeat of its message has the same ID. A receiver must keep one alert for one ID. For each message, the state file has one of these outcomes:

| Outcome | Meaning |
|---|---|
| `not_sent` | No connection. The route did not get the message |
| `refused` | The route answered with an error |
| `unknown` | The message went out, and no complete answer came back, or the monitor stopped before the answer. The route possibly has it |
| `accepted` | The route answered with a 2xx status. This does not show that a person has it |

An incident is acknowledged only when a route says so for its ID. After `not_sent`, `refused` or `unknown`, the monitor uses the other route in the same cycle. After `accepted` with no acknowledgement, it waits for `acknowledge_seconds` and then uses the other route. After `max_attempts` it sends no more messages for that incident, but it continues to ask for the acknowledgement.

To use a different alert service, give it a small adapter with the same three requests: `POST /alerts`, `GET /alerts/<incident>` and `POST /beats`. The adapter also needs the rule for a missing beat.

## Limits

- The monitor finds a failure after `confirm` cycles. With the example configuration, that is approximately one minute, plus the age limit for a stopped prober or stale metrics.
- The synthetic operation shows one path of the App. It does not show that each answer to a user is correct.
- If the computer of the monitor and the two routes stop at the same time, there is no alert. Put them in different failure domains.
- The window of the metrics loses the last requests of a check pod that stops between two scrapes.
- The spans of an App are not a part of this example. They can get an optional interface later ([#671](https://github.com/mohanraj00/koodam/issues/671)).

## Test the example

`python3 -B -m unittest tests.test_app_monitor` tests the classification, the incidents and the delivery with local servers. `test/e2e/testdata/app_monitor_trial.py` starts the real processes, plants each failure and records the time to each alert. The kind test uses it with an App, its claim check and the real metrics endpoint.
