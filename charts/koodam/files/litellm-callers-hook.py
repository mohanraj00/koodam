# Copyright 2026 Mohan Raj.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""The caller hook of the bundled LiteLLM gateway.

It counts the requests and the spend of each caller of a tenant in the current period, and it
refuses a caller at its limit. The egress proxy sets the caller from the signed tenant token.
docs/tenants.md has the rules. The records of LiteLLM must not get the caller label.
"""
import asyncio
import time
import uuid
from collections import Counter
from datetime import datetime, timedelta, timezone

from fastapi import Depends, HTTPException, Request
from litellm.integrations.custom_logger import CustomLogger

CALLER = "koodam-caller"
CUSTOMER = "x-litellm-customer-id"
PERIODS = {"Hour": timedelta(hours=1), "Day": timedelta(days=1)}
# TOP is the maximum number of callers in one answer. CLEAN is the time between 2 deletes of the
# records of an old period, in seconds. LOST is the age at which a call with no result goes.
TOP, CLEAN, LOST = 500, 60, 3600
# OPEN is the maximum number of calls with no result for one customer. LATE is the time for which a
# failed call stays, in seconds, and FAILED is the maximum number of failed calls.
OPEN, LATE, FAILED = 1000, 60, 10000

SCHEMA = (
    "CREATE SCHEMA IF NOT EXISTS koodam",
    "CREATE TABLE IF NOT EXISTS koodam.caller_limit (customer text PRIMARY KEY, period text NOT NULL, "
    "requests bigint, spend double precision)",
    "CREATE TABLE IF NOT EXISTS koodam.caller_use (customer text, caller text, period_end bigint NOT NULL, "
    "requests bigint NOT NULL, spend double precision NOT NULL, PRIMARY KEY (customer, caller))",
)
ADD = (
    "INSERT INTO koodam.caller_use AS u VALUES ($1, $2, $3::bigint, 1, $4::double precision) "
    "ON CONFLICT (customer, caller) DO UPDATE SET "
    "requests = CASE WHEN u.period_end = EXCLUDED.period_end THEN u.requests + 1 ELSE 1 END, "
    "spend = CASE WHEN u.period_end = EXCLUDED.period_end THEN u.spend + EXCLUDED.spend ELSE EXCLUDED.spend END, "
    "period_end = EXCLUDED.period_end"
)


def period_end(period, now=None):
    """Give back the end of the current period in Unix seconds: a full hour or 00:00 UTC."""
    now = now or datetime.now(timezone.utc)
    start = now.replace(minute=0, second=0, microsecond=0)
    if period == "Day":
        start = start.replace(hour=0)
    return int((start + PERIODS[period]).timestamp())


def refuse(status, reason, text):
    raise HTTPException(status_code=status, detail={"error": reason + ": " + text})


def header(headers, name):
    return [v for k, v in headers.items() if isinstance(k, str) and k.lower() == name]


def remove(item, depth=0):
    """Remove the caller from each copy of the headers in the request data."""
    if isinstance(item, dict):
        for key in [k for k in item if isinstance(k, str) and k.lower() == CALLER]:
            del item[key]
        if depth < 4:
            for value in item.values():
                remove(value, depth + 1)


def new_call_id(data):
    """Give the call a new ID. A client can set the ID, and then two callers can have the same one."""
    call = data["litellm_call_id"] = str(uuid.uuid4())
    log = data.get("litellm_logging_obj")
    if log is not None:
        log.litellm_call_id = log.model_call_details["litellm_call_id"] = call
    return call


def at_limit(limit, use):
    return any(limit[k] is not None and use[k] >= limit[k] for k in ("requests", "spend"))


class Store:
    """The limits and the use in the schema koodam of the gateway database."""

    def __init__(self):
        self.ready, self.cleaned, self.lock = False, 0.0, asyncio.Lock()

    async def db(self):
        from litellm.proxy import proxy_server
        db = proxy_server.prisma_client.db
        async with self.lock:
            if not self.ready:
                for statement in SCHEMA:
                    await db.execute_raw(statement)
                self.ready = True
            if time.monotonic() - self.cleaned >= CLEAN or not self.cleaned:
                await db.execute_raw("DELETE FROM koodam.caller_use WHERE period_end <= $1::bigint", int(time.time()))
                self.cleaned = time.monotonic()
        return db

    async def limit(self, customer):
        rows = await (await self.db()).query_raw(
            "SELECT period, requests, spend FROM koodam.caller_limit WHERE customer = $1", customer)
        return rows[0] if rows else None

    async def set_limit(self, customer, period, requests, spend):
        await (await self.db()).execute_raw(
            "INSERT INTO koodam.caller_limit VALUES ($1, $2, $3::bigint, $4::double precision) ON CONFLICT (customer) "
            "DO UPDATE SET period = EXCLUDED.period, requests = EXCLUDED.requests, spend = EXCLUDED.spend",
            customer, period, requests, spend)

    async def delete(self, customer):
        db = await self.db()
        await db.execute_raw("DELETE FROM koodam.caller_limit WHERE customer = $1", customer)
        await db.execute_raw("DELETE FROM koodam.caller_use WHERE customer = $1", customer)

    async def use(self, customer, caller, end):
        rows = await (await self.db()).query_raw(
            "SELECT requests, spend FROM koodam.caller_use WHERE customer = $1 AND caller = $2 AND period_end = $3::bigint",
            customer, caller, end)
        return rows[0] if rows else {"requests": 0, "spend": 0.0}

    async def all(self, customer, end):
        return await (await self.db()).query_raw(
            "SELECT caller, requests, spend FROM koodam.caller_use WHERE customer = $1 AND period_end = $2::bigint "
            "ORDER BY spend DESC, requests DESC, caller", customer, end)

    async def add(self, customer, caller, end, spend):
        await (await self.db()).execute_raw(ADD, customer, caller, end, spend)


class CallerHook(CustomLogger):
    """Count the calls of each caller, and refuse a caller at its limit."""

    def __init__(self, store=None):
        super().__init__()
        self.store = store or Store()
        # calls has the customer, the caller and the start time of each call that has no result yet. The
        # oldest call is first. open has the number of these calls for each customer. failed has the
        # calls that failed a short time ago.
        self.calls, self.open, self.failed = {}, Counter(), {}

    def take(self, call_id):
        call = self.calls.pop(call_id, None)
        if call:
            self.open[call[0]] -= 1
            if not self.open[call[0]]:
                del self.open[call[0]]
        return call

    def clean(self, now):
        while self.calls and now - self.calls[old := next(iter(self.calls))][2] > LOST:
            self.take(old)
        while self.failed and (len(self.failed) > FAILED or now - self.failed[next(iter(self.failed))][2] > LATE):
            del self.failed[next(iter(self.failed))]

    async def async_pre_call_hook(self, user_api_key_dict, cache, data, call_type):
        if not isinstance(data, dict):
            return data
        headers = (data.get("proxy_server_request") or {}).get("headers") or {}
        callers, customers = header(headers, CALLER), header(headers, CUSTOMER)
        for name in ("proxy_server_request", "metadata", "litellm_metadata"):
            remove(data.get(name))
        remove(getattr(data.get("secret_fields"), "raw_headers", None))
        if len(customers) != 1:
            return data
        customer, limit, full, failed = customers[0], None, False, False
        try:
            limit = await self.store.limit(customer)
            if limit and len(callers) == 1:
                full = at_limit(limit, await self.store.use(customer, callers[0], period_end(limit["period"])))
        except Exception:
            failed = True
        if failed:
            # This is not in the except block, because the database error can have the caller label.
            refuse(503, "CallerUseNotAvailable", "the gateway cannot read the limits of the caller.")
        if not limit:
            return data
        if len(callers) != 1 or not callers[0]:
            refuse(403, "CallerMissing", "the model call has no caller.")
        if full:
            refuse(429, "CallerQuotaExceeded", "the caller is at a limit of the current period.")
        now = time.monotonic()
        self.clean(now)
        if self.open[customer] >= OPEN:
            refuse(429, "CallerCallsOpen", "the customer has too many model calls with no result.")
        self.calls[new_call_id(data)] = (customer, callers[0], now)
        self.open[customer] += 1
        return data

    async def async_post_call_failure_hook(self, request_data, original_exception, user_api_key_dict, traceback_str=None):
        # LiteLLM calls this one time, after the last attempt. The model can have given a reply before
        # the failure, and the event of this success can come later. Thus the call stays for LATE.
        call = self.take(request_data.get("litellm_call_id"))
        if call:
            now = time.monotonic()
            self.failed[request_data["litellm_call_id"]] = (*call[:2], now)
            self.clean(now)

    async def async_log_success_event(self, kwargs, response_obj, start_time, end_time):
        # There is no failure event here. LiteLLM sends one for each attempt, and a retry with the same
        # ID can be successful. A call with no result and no failure goes after the time LOST.
        call_id = kwargs.get("litellm_call_id")
        call = self.take(call_id) or self.failed.pop(call_id, None)
        if not call:
            return
        try:
            limit = await self.store.limit(call[0])
            if limit:
                await self.store.add(call[0], call[1], period_end(limit["period"]), float(kwargs.get("response_cost") or 0))
        except Exception as err:
            print("koodam_callers: the use of a caller is not written:", type(err).__name__, flush=True)


def valid_limit(body):
    """Examine the limits that the controller sends."""
    requests, spend = body.get("requests"), body.get("spend")
    return body.get("period") in PERIODS and (
        requests is None or type(requests) is int and requests > 0) and (
        spend is None or type(spend) in (int, float) and 0 < spend < float("inf"))


def routes(hook):
    """Add the routes of the controller. Only the master key can use them."""
    from litellm.proxy.auth.user_api_key_auth import user_api_key_auth
    from litellm.proxy.proxy_server import app

    async def admin(key=Depends(user_api_key_auth)):
        if getattr(key.user_role, "value", key.user_role) != "proxy_admin":
            refuse(403, "NotPermitted", "this route needs the master key.")

    async def put(customer: str, request: Request):
        body = await request.json()
        if not isinstance(body, dict) or not valid_limit(body):
            refuse(400, "LimitInvalid", "the limits of the callers are not valid.")
        await hook.store.set_limit(customer, body["period"], body.get("requests"), body.get("spend"))
        return {}

    async def get(customer: str):
        limit = await hook.store.limit(customer)
        if not limit:
            refuse(404, "LimitMissing", "the customer has no limits for its callers.")
        end = period_end(limit["period"])
        rows = await hook.store.all(customer, end)
        return {"periodEnd": end, "count": len(rows), "callers": rows[:TOP],
                "exceeded": [r["caller"] for r in rows if at_limit(limit, r)]}

    async def delete(customer: str):
        await hook.store.delete(customer)
        return {}

    for method, call in (("PUT", put), ("GET", get), ("DELETE", delete)):
        app.add_api_route("/koodam/callers", call, methods=[method], dependencies=[Depends(admin)], include_in_schema=False)


handler = CallerHook()
routes(handler)
