"""Probe one App operation, and send bounded alerts from outside its cluster.

`probe` does one synthetic operation and writes its result. `watch` reads that
result, the metrics of the claim check and the batch snapshot. Run the two as
separate processes, so that a stopped prober is visible.
"""

import argparse
from contextlib import contextmanager
import html
import http.client
import json
import os
from pathlib import Path
import re
import select
import ssl
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit

NAME = re.compile(r"[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?")
SAMPLE = re.compile(r"(\w+)\{(.*)\} ([0-9.eE+-]+)$")
LABEL = re.compile(r'(\w+)="([^"]*)"')
PROBE_FAILURES = {"wrong_result", "dependency_unavailable", "http_error",
                  "credential_refused", "unreachable"}
UNKNOWN = {"probe_stale", "metrics_stale", "no_samples", "batch_stale"}
METRICS_PORT = 15079
MAX_BODY = 65536
MAX_HISTORY = 200
CLOCK_SKEW = 5


def write(path, text):
    """Replace a private file in one step. A reader never sees a part of it."""
    with tempfile.NamedTemporaryFile("w", dir=Path(path).parent, delete=False) as out:
        out.write(text)
    os.replace(out.name, path)


def read_json(path):
    try:
        return json.loads(Path(path).read_text())
    except (OSError, ValueError):
        return None


def read_token(path):
    """Read a token of one line. The error of `http.client` for a bad header has its value."""
    token = Path(path).read_bytes().strip().decode("ascii", "replace")
    if not re.fullmatch(r"[!-~]+", token):
        raise OSError("The token file does not have one line of printable ASCII text.")
    return token


class Lost(Exception):
    """The request went out, and no complete answer came back."""


def request(target, method, suffix="", body=None):
    """Send one request with no redirect, and give its status and a bounded body."""
    url = urlsplit(target["url"])
    timeout = target.get("timeout_seconds", 10)
    if url.scheme == "https":
        context = ssl.create_default_context(cafile=target.get("ca_file"))
        connection = http.client.HTTPSConnection(url.hostname, url.port, timeout=timeout,
                                                 context=context)
    else:
        connection = http.client.HTTPConnection(url.hostname, url.port, timeout=timeout)
    headers = {"Content-Type": "application/json"} if body is not None else {}
    if target.get("token_file"):
        headers["Authorization"] = "Bearer " + read_token(target["token_file"])
    path = url.path.rstrip("/") + suffix if suffix else url.path or "/"
    path += f"?{url.query}" if url.query else ""
    try:
        connection.connect()
        try:
            connection.request(method, path, body, headers)
            answer = connection.getresponse()
            return answer.status, answer.read(MAX_BODY + 1)
        except (OSError, http.client.HTTPException) as error:
            raise Lost from error
    finally:
        connection.close()


def probe(config):
    """Classify one synthetic operation. The result has no part of the answer."""
    target = config["probe"]
    try:
        status, body = request(target, "GET")
    except (OSError, Lost):
        return "unreachable"
    if status == target["dependency_status"]:
        return "dependency_unavailable"
    if status in (401, 403):
        return "credential_refused"
    if status != 200:
        return "http_error"
    try:
        return "ok" if json.loads(body) == target["expected"] else "wrong_result"
    except ValueError:
        return "wrong_result"


def samples(text):
    for line in text.splitlines():
        match = SAMPLE.match(line)
        if match:
            yield match[1], dict(LABEL.findall(match[2])), float(match[3])


def counters(text):
    """Keep three sums of one claim-check replica, and no label value."""
    sums = {"requests": 0, "errors": 0, "accepted": 0}
    found = False
    for name, labels, value in samples(text):
        if name == "koodam_app_requests_total":
            found = True
            sums["requests"] += value
            if labels.get("status_class") == "5xx":
                sums["errors"] += value
        elif name == "koodam_app_claim_decisions_total" and labels.get("reason") == "ok":
            sums["accepted"] += value
    if not found:
        raise ValueError("No request metric.")
    return sums


@contextmanager
def forwarded(namespace, pod):
    """Forward a free local port to the private metrics port of one pod."""
    process = subprocess.Popen(
        ["kubectl", "-n", namespace, "port-forward", "--address=127.0.0.1",
         f"pod/{pod}", f":{METRICS_PORT}"],
        stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, bufsize=0)
    try:
        ready, _, _ = select.select([process.stdout], [], [], 15)
        port = ready and re.search(rb"127\.0\.0\.1:(\d+)", process.stdout.readline())
        if not port:
            raise OSError("No port forward.")
        yield int(port[1])
    finally:
        process.kill()
        process.communicate()


def scrape(source):
    """Read each replica with the Kubernetes identity of the operator."""
    listed = subprocess.run(
        ["kubectl", "-n", source["namespace"], "get", "pods", "-l",
         # The check pods of each App namespace are in one namespace.
         f"koodam.dev/claim-namespace={source['app_namespace']},koodam.dev/claim-app={source['app']}",
         "--request-timeout=10s", "-o", "json"],
        capture_output=True, check=True, timeout=15)
    replicas = {}
    for pod in json.loads(listed.stdout)["items"]:
        if pod["status"].get("phase") != "Running" or "deletionTimestamp" in pod["metadata"]:
            continue
        restarts = sum(item["restartCount"] for item in pod["status"]["containerStatuses"])
        with forwarded(source["namespace"], pod["metadata"]["name"]) as port:
            status, body = request({"url": f"http://127.0.0.1:{port}/metrics"}, "GET")
        if status != 200 or len(body) > MAX_BODY:
            raise ValueError("No complete metrics.")
        # A restart sets the counters to zero, so it starts a new series.
        replicas[f"{pod['metadata']['uid']}/{restarts}"] = counters(body.decode())
    if not replicas:
        raise ValueError("No replica.")
    return replicas


def add_scrape(state, now, replicas, limit):
    """Add the counter increases since the last scrape to the window."""
    before = state.get("replicas")
    # After a gap, the time of an increase is not known. Start from the new counts.
    if before is not None and now - state["scraped"] <= limit:
        total = {"time": now, "requests": 0, "errors": 0, "accepted": 0}
        for key, sums in replicas.items():
            last = before.get(key, {})
            for name, value in sums.items():
                old = last.get(name, 0)
                total[name] += value - old if value >= old else value
        state.setdefault("window", []).append(total)
    state["replicas"], state["scraped"] = replicas, now


def probe_reasons(result, now, limit):
    try:
        if not -CLOCK_SKEW <= now - result["time"] <= limit:
            return ["probe_stale"]
        if result["reason"] == "ok":
            return []
        return [result["reason"]] if result["reason"] in PROBE_FAILURES else ["probe_stale"]
    except (KeyError, TypeError):
        return ["probe_stale"]


def metrics_reasons(state, now, source):
    if now - state.get("scraped", 0) > source["stale_seconds"]:
        return ["metrics_stale"]
    state["window"] = [item for item in state.get("window", [])
                       if now - item["time"] < source["window_seconds"]]
    requests, errors, accepted = (sum(item[name] for item in state["window"])
                                  for name in ("requests", "errors", "accepted"))
    if requests == 0:
        return ["no_samples"]
    if accepted == 0:
        return ["claims_refused"]
    return ["app_errors"] if errors / requests >= source["error_share"] else []


def batch_reasons(source, now):
    """Read a snapshot of examples/batch-alerts/collect.py."""
    try:
        found = list(samples(Path(source["file"]).read_text()))
        taken = max(value for name, _, value in found
                    if name == "koodam_example_batch_snapshot_timestamp_seconds")
    except (OSError, ValueError):
        return ["batch_stale"]
    if not -CLOCK_SKEW <= now - taken <= source["stale_seconds"]:
        return ["batch_stale"]
    reasons = set()
    try:
        for name, labels, value in found:
            for metric, reason in (("slot_missed", "missed_run"), ("slot_failed", "failed_run")):
                if name == f"koodam_example_batch_{metric}" and value == 1:
                    reasons.add(f"{reason}.{int(labels['slot'])}")
    except (KeyError, ValueError):
        return ["batch_stale"]
    return sorted(reasons)


def update(state, config, now, signals):
    """Open and close incidents after the confirmed number of equal cycles."""
    incidents, pending = state.setdefault("incidents", {}), state.setdefault("pending", {})
    current = {f"{signal}.{reason}" for signal, reasons in signals.items() for reason in reasons}
    for key in [key for key in pending if key not in current]:
        del pending[key]
    for key in sorted(current):
        if key in incidents:
            incidents[key].update(last=now, clear=0)
            continue
        pending.setdefault(key, {"first": now, "count": 0})["count"] += 1
        if pending[key]["count"] >= config["confirm"]:
            first = pending.pop(key)["first"]
            incidents[key] = {"id": f"{config['app']}.{key}.{first}", "first": first,
                              "last": now, "clear": 0, "attempts": [], "acknowledged": None}
    for key in [key for key in incidents if key not in current]:
        # An unknown signal is not a recovery, and it starts the count again.
        if UNKNOWN.intersection(signals.get(key.split(".")[0], ["batch_stale"])):
            incidents[key]["clear"] = 0
            continue
        incidents[key]["clear"] += 1
        if incidents[key]["clear"] >= config["confirm"]:
            closed = incidents.pop(key)
            state.setdefault("history", []).append({**closed, "closed": now})
    state["history"] = state.get("history", [])[-MAX_HISTORY:]


def acknowledged(route, incident):
    try:
        status, body = request(route, "GET", f"/alerts/{incident['id']}")
        answer = json.loads(body)
        return (status == 200 and answer["incident"] == incident["id"]
                and answer["acknowledged"] is True)
    except (OSError, Lost, ValueError, KeyError, TypeError):
        return False


def send(route, config, key, incident):
    signal, reason = key.split(".", 1)
    message = {"version": 1, "incident": incident["id"], "app": config["app"],
               "signal": signal, "reason": reason, "first_observed": incident["first"]}
    try:
        status, _ = request(route, "POST", "/alerts", json.dumps(message))
    except Lost:
        return "unknown"
    except OSError:
        return "not_sent"
    return "accepted" if 200 <= status < 300 else "refused"


def deliver(state, config, save, clock=time.time):
    """Use the next route when the last attempt has no acknowledgement.

    Save each attempt before its message goes out. After a stop, the next
    start then knows that the route possibly has the message.
    """
    routes = config["routes"]
    for key, incident in state.get("incidents", {}).items():
        attempts = incident["attempts"]
        for _ in range(len(routes) + 1):
            if incident["acknowledged"]:
                break
            for index in sorted({item["route"] for item in attempts
                                 if item["outcome"] in ("accepted", "unknown")}):
                if acknowledged(routes[index], incident):
                    incident["acknowledged"] = {"route": index, "time": int(clock())}
                    break
            if incident["acknowledged"] or len(attempts) >= config["max_attempts"]:
                break
            if (attempts and attempts[-1]["outcome"] == "accepted"
                    and clock() - attempts[-1]["time"] < config["acknowledge_seconds"]):
                break
            if len([item for item in attempts if item["cycle"] == state["cycle"]]) >= len(routes):
                break
            index = len(attempts) % len(routes)
            attempt = {"route": index, "cycle": state["cycle"], "time": int(clock()),
                       "outcome": "unknown"}
            attempts.append(attempt)
            save()
            attempt["outcome"] = send(routes[index], config, key, incident)
            save()


def page(state, config, now, signals):
    """Make the private status page. It has fixed words, the App name and times."""
    rows = ""
    for signal, reasons in signals.items():
        status = "unknown" if UNKNOWN.intersection(reasons) else "failed" if reasons else "ok"
        rows += f"<tr><td>{signal}<td>{status}<td>{html.escape(', '.join(reasons))}</tr>"
    alerts = ""
    for incident in state.get("incidents", {}).values():
        outcome = ("acknowledged" if incident["acknowledged"]
                   else incident["attempts"][-1]["outcome"] if incident["attempts"] else "waiting")
        alerts += f"<tr><td>{html.escape(incident['id'])}<td>{outcome}</tr>"
    return (f"<!doctype html><meta charset=utf-8><meta http-equiv=refresh content=30>"
            f"<title>{config['app']}</title><h1>{config['app']}</h1>"
            f"<p>Last cycle: {time.strftime('%Y-%m-%d %H:%M:%SZ', time.gmtime(now))}. "
            f"If this time is old, the state is unknown.</p>"
            f"<table><tr><th>Signal<th>State<th>Reason</tr>{rows}</table>"
            f"<h2>Open incidents</h2><table><tr><th>Incident<th>Delivery</tr>{alerts}</table>\n")


def cycle(config, folder, clock=time.time, read_metrics=scrape):
    """Do one watch cycle, and keep the state for the next one."""
    path = folder / "state.json"
    state = read_json(path) or {}
    state["cycle"] = state.get("cycle", 0) + 1
    now = int(clock())
    signals = {"probe": probe_reasons(read_json(folder / "probe.json"), now,
                                      config["probe"]["stale_seconds"])}
    if "metrics" in config:
        try:
            add_scrape(state, now, read_metrics(config["metrics"]),
                       config["metrics"]["stale_seconds"])
        except (subprocess.SubprocessError, OSError, Lost, ValueError, KeyError, TypeError):
            pass  # The age of the last scrape shows the failure.
        signals["metrics"] = metrics_reasons(state, now, config["metrics"])
    if "batch" in config:
        signals["batch"] = batch_reasons(config["batch"], now)
    update(state, config, now, signals)

    def save():
        write(path, json.dumps(state))

    save()
    deliver(state, config, save, clock)
    save()
    write(folder / "status.html", page(state, config, now, signals))
    # Each receiver has its own rule for a missing beat.
    for route in config["routes"]:
        try:
            request(route, "POST", "/beats", json.dumps({"version": 1, "app": config["app"]}))
        except (OSError, Lost):
            pass
    return signals


def load(path):
    config = json.loads(Path(path).read_text())
    routes = config["routes"]
    for target in [config["probe"], *routes]:
        url = urlsplit(target["url"])
        if url.scheme != "https" and not (url.scheme == "http" and url.hostname == "127.0.0.1"):
            raise ValueError("Use https. Only 127.0.0.1 can use http.")
        if url.username or url.password:
            raise ValueError("Put the token in token_file.")
    numbers = [config["period_seconds"], config["confirm"], config["max_attempts"],
               config["acknowledge_seconds"], config["probe"]["stale_seconds"]]
    if (config["version"] != 1 or not NAME.fullmatch(config["app"]) or len(routes) != 2
            or min(numbers) < 1 or config["max_attempts"] > 20
            or "expected" not in config["probe"] or "dependency_status" not in config["probe"]):
        raise ValueError("The configuration is not complete.")
    if "metrics" in config:
        source = config["metrics"]
        if not (NAME.fullmatch(source["namespace"]) and NAME.fullmatch(source["app_namespace"])
                and NAME.fullmatch(source["app"])
                and 0 < source["error_share"] <= 1
                and 0 < source["stale_seconds"] < source["window_seconds"]):
            # With a shorter window, a failed scrape looks like an App with no request.
            raise ValueError("The metrics source is not correct.")
    if "batch" in config and not (config["batch"]["file"] and config["batch"]["stale_seconds"] > 0):
        raise ValueError("The batch source is not complete.")
    return config


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["probe", "watch"])
    parser.add_argument("--config", required=True)
    parser.add_argument("--folder", required=True, type=Path,
                        help="Private folder for the result, the state and the status page")
    parser.add_argument("--once", action="store_true", help="Do one cycle and stop")
    args = parser.parse_args()
    try:
        config = load(args.config)
    except (OSError, ValueError, KeyError, TypeError) as error:
        detail = str(error) if type(error) is ValueError else "The configuration is not correct."
        parser.error(detail)
    while True:
        start = time.monotonic()
        if args.command == "probe":
            reason = probe(config)
            write(args.folder / "probe.json",
                  json.dumps({"reason": reason, "time": int(time.time())}))
            print(reason, flush=True)
        else:
            print(json.dumps(cycle(config, args.folder)), flush=True)
        if args.once:
            return 0
        time.sleep(max(0, config["period_seconds"] - (time.monotonic() - start)))


if __name__ == "__main__":
    sys.exit(main())
