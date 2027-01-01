"""Tests of the caller hook of the gateway (config/gateway/koodam_callers.py)."""
import asyncio
import contextlib
import importlib.util
import io
import pathlib
import sys
import types
import unittest
from datetime import datetime, timezone
from unittest import mock

HOOK = pathlib.Path(__file__).resolve().parents[1] / "config" / "gateway" / "koodam_callers.py"
CUSTOMER = "library/branch-north"


class HTTPError(Exception):
    def __init__(self, status_code, detail):
        super().__init__(detail)
        self.status_code, self.detail = status_code, detail


class App:
    def __init__(self):
        self.routes = {}

    def add_api_route(self, path, call, methods, dependencies, include_in_schema):
        assert len(dependencies) == 1 and not include_in_schema
        self.routes[methods[0]] = (path, call, dependencies[0])


def load():
    """Load the hook with stand-ins for the modules that only the gateway image has."""
    modules = {n: types.ModuleType(n) for n in (
        "fastapi", "litellm", "litellm.integrations", "litellm.integrations.custom_logger", "litellm.proxy",
        "litellm.proxy.auth", "litellm.proxy.auth.user_api_key_auth", "litellm.proxy.proxy_server")}
    modules["fastapi"].HTTPException = HTTPError
    modules["fastapi"].Request = object
    modules["fastapi"].Depends = lambda call: call
    modules["litellm.integrations.custom_logger"].CustomLogger = type("CustomLogger", (), {})
    modules["litellm.proxy.auth.user_api_key_auth"].user_api_key_auth = None
    modules["litellm.proxy.proxy_server"].app = app = App()
    spec = importlib.util.spec_from_file_location("koodam_callers_under_test", HOOK)
    module = importlib.util.module_from_spec(spec)
    with mock.patch.dict(sys.modules, modules):
        spec.loader.exec_module(module)
    return module, app


class Store:
    """A stand-in for the database."""

    def __init__(self, **limit):
        self.limits = {CUSTOMER: {"period": "Day", "requests": None, "spend": None, **limit}}
        self.uses, self.error = {}, None

    async def limit(self, customer):
        if self.error:
            raise self.error
        return self.limits.get(customer)

    async def use(self, customer, caller, end):
        return self.uses.get((customer, caller, end), {"requests": 0, "spend": 0.0})

    async def add(self, customer, caller, end, spend):
        if self.error:
            raise self.error
        use = await self.use(customer, caller, end)
        self.uses[(customer, caller, end)] = {"requests": use["requests"] + 1, "spend": use["spend"] + spend}

    async def all(self, customer, end):
        return [{"caller": k[1], **v} for k, v in self.uses.items() if k[0] == customer and k[2] == end]


def request(caller="reader-1", customer=CUSTOMER, call="c1"):
    headers = {"Content-Type": "application/json"}
    if caller is not None:
        headers["Koodam-Caller"] = caller
    if customer:
        headers["x-litellm-customer-id"] = customer
    return {"model": "m", "litellm_call_id": call, "proxy_server_request": {"headers": headers},
            "metadata": {"headers": dict(headers), "requester": {"headers": dict(headers)}},
            "secret_fields": types.SimpleNamespace(raw_headers=dict(headers))}


class CallerHookTest(unittest.TestCase):
    def setUp(self):
        self.module, self.app = load()

    def hook(self, **limit):
        return self.module.CallerHook(Store(**limit))

    def before(self, hook, data):
        try:
            return asyncio.run(hook.async_pre_call_hook(None, None, data, "completion"))
        except HTTPError as err:
            self.assertNotIn("reader", str(err.detail))
            return err

    def after(self, hook, cost, call="c1"):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            asyncio.run(hook.async_log_success_event({"litellm_call_id": call, "response_cost": cost}, None, None, None))
        return out.getvalue()

    def refused(self, result, status, reason):
        self.assertIsInstance(result, HTTPError)
        self.assertEqual((result.status_code, result.detail["error"].split(":")[0]), (status, reason))

    def test_refuses_only_the_caller_at_its_limit(self):
        for limit, calls in (({"spend": 0.2}, 2), ({"requests": 3}, 3)):
            hook = self.hook(**limit)
            for n in range(calls):
                self.assertIsInstance(self.before(hook, request(call=str(n))), dict)
                self.assertEqual(self.after(hook, 0.1, str(n)), "")
            self.refused(self.before(hook, request()), 429, "CallerQuotaExceeded")
            self.assertIsInstance(self.before(hook, request("reader-2")), dict)
            self.assertIsInstance(self.before(hook, request(customer="library/branch-south")), dict)

    def test_removes_the_caller_from_each_copy_of_the_headers(self):
        for customer in (CUSTOMER, "library/no-limits", None):
            data = self.before(self.hook(), request("reader-1", customer))
            self.assertNotIn("reader-1", str(data))

    def test_keeps_no_record_without_limits_for_the_callers(self):
        hook = self.hook()
        self.before(hook, request(customer="library/no-limits"))
        self.after(hook, 1)
        self.assertEqual((hook.calls, hook.store.uses), ({}, {}))

    def test_refuses_a_call_with_no_caller(self):
        for caller in (None, ""):
            self.refused(self.before(self.hook(), request(caller)), 403, "CallerMissing")
        data = request()
        data["proxy_server_request"]["headers"]["koodam-caller"] = "reader-2"
        self.refused(self.before(self.hook(), data), 403, "CallerMissing")

    def fail(self, hook, call="c1"):
        event = getattr(hook, "async_log_failure_event", None)
        if event:
            asyncio.run(event({"litellm_call_id": call}, None, None, None))

    def test_a_failed_call_adds_nothing(self):
        hook = self.hook()
        self.before(hook, request())
        self.fail(hook)
        self.assertEqual(hook.store.uses, {})

    def test_counts_a_call_that_is_successful_after_a_failed_attempt(self):
        hook = self.hook(requests=1)
        self.before(hook, request())
        self.fail(hook)
        self.after(hook, 1)
        self.assertEqual(hook.calls, {})
        self.refused(self.before(hook, request(call="c2")), 429, "CallerQuotaExceeded")

    def test_counts_each_call_with_the_same_id(self):
        hook = self.hook(requests=3)
        for _ in range(3):
            self.before(hook, request())
        for _ in range(3):
            self.after(hook, 1)
        self.assertEqual(hook.calls, {})
        self.refused(self.before(hook, request()), 429, "CallerQuotaExceeded")

    def test_a_database_error_stops_the_call_and_shows_no_caller(self):
        hook = self.hook()
        self.before(hook, request())
        hook.store.error = RuntimeError("bad value reader-1")
        out = self.after(hook, 1)
        self.assertIn("RuntimeError", out)
        self.assertNotIn("reader-1", out)
        err = self.before(hook, request())
        self.refused(err, 503, "CallerUseNotAvailable")
        self.assertIsNone(err.__context__)

    def test_a_call_with_no_result_goes_after_a_time(self):
        hook = self.hook()
        self.before(hook, request(call="old"))
        with mock.patch.object(self.module.time, "monotonic", return_value=self.module.time.monotonic() + 3601):
            self.before(hook, request(call="new"))
        self.assertEqual(list(hook.calls), ["new"])

    def test_old_calls_with_an_id_in_use_go_after_a_time(self):
        hook, start = self.hook(), self.module.time.monotonic()
        for after, call in ((0, "same"), (1, "other"), (3000, "same"), (3602, "same")):
            with mock.patch.object(self.module.time, "monotonic", return_value=start + after):
                self.before(hook, request(call=call))
        self.assertEqual({c: len(v) for c, v in hook.calls.items()}, {"same": 2})

    def test_the_end_of_a_period_is_a_full_hour_or_midnight(self):
        now = datetime(2026, 12, 31, 23, 59, 59, tzinfo=timezone.utc)
        for period in ("Hour", "Day"):
            self.assertEqual(self.module.period_end(period, now), int(datetime(2027, 1, 1, tzinfo=timezone.utc).timestamp()))
        self.assertEqual(self.module.period_end("Hour", now.replace(hour=5)),
                         int(datetime(2026, 12, 31, 6, tzinfo=timezone.utc).timestamp()))

    def test_only_the_master_key_can_use_the_routes(self):
        self.assertEqual(set(self.app.routes), {"PUT", "GET", "DELETE"})
        for path, _, admin in self.app.routes.values():
            self.assertEqual(path, "/koodam/callers")
            asyncio.run(admin(types.SimpleNamespace(user_role="proxy_admin")))
            with self.assertRaises(HTTPError) as got:
                asyncio.run(admin(types.SimpleNamespace(user_role="internal_user")))
            self.assertEqual(got.exception.status_code, 403)

    def test_refuses_limits_that_are_not_valid(self):
        good = {"period": "Day", "requests": 1, "spend": 0.5}
        self.assertTrue(self.module.valid_limit(good))
        self.assertTrue(self.module.valid_limit({"period": "Hour"}))
        for bad in ({"period": "Week"}, {"requests": 0}, {"requests": True}, {"requests": "1"}, {"spend": 0},
                    {"spend": float("inf")}, {"spend": float("nan")}):
            self.assertFalse(self.module.valid_limit({**good, **bad}), bad)

    def test_the_answer_has_each_caller_at_its_limit(self):
        self.module.handler.store = store = Store(requests=1)
        end = self.module.period_end("Day")
        store.uses = {(CUSTOMER, "reader-%d" % n, end): {"requests": n % 2, "spend": 0.0} for n in range(600)}
        got = asyncio.run(self.app.routes["GET"][1](CUSTOMER))
        self.assertEqual((got["count"], len(got["callers"]), len(got["exceeded"]), got["periodEnd"]), (600, 500, 300, end))


if __name__ == "__main__":
    unittest.main()
