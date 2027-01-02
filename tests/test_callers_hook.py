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
    log = types.SimpleNamespace(litellm_call_id=call, model_call_details={"litellm_call_id": call})
    return {"model": "m", "litellm_call_id": call, "litellm_logging_obj": log, "proxy_server_request": {"headers": headers},
            "metadata": {"headers": dict(headers), "requester": {"headers": dict(headers)}},
            "secret_fields": types.SimpleNamespace(raw_headers=dict(headers))}


class CallerHookTest(unittest.TestCase):
    def setUp(self):
        self.module, self.app = load()
        # ids has the ID that the hook gave to the last call with each ID of a client.
        self.ids = {}

    def hook(self, **limit):
        return self.module.CallerHook(Store(**limit))

    def before(self, hook, data):
        call = data["litellm_call_id"]
        try:
            out = asyncio.run(hook.async_pre_call_hook(None, None, data, "completion"))
            log = out["litellm_logging_obj"]
            self.ids[call] = out["litellm_call_id"]
            self.assertEqual((log.litellm_call_id, log.model_call_details["litellm_call_id"]), (self.ids[call],) * 2)
            return out
        except HTTPError as err:
            self.assertNotIn("reader", str(err.detail))
            return err

    def after(self, hook, cost, call="c1"):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            asyncio.run(hook.async_log_success_event({"litellm_call_id": self.ids.get(call, call), "response_cost": cost}, None, None, None))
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

    def attempt_fails(self, hook, call="c1"):
        event = getattr(hook, "async_log_failure_event", None)
        if event:
            asyncio.run(event({"litellm_call_id": self.ids[call]}, None, None, None))

    def test_a_failed_call_adds_nothing(self):
        hook = self.hook()
        self.before(hook, request())
        self.attempt_fails(hook)
        self.assertEqual(hook.store.uses, {})

    def test_counts_a_call_that_is_successful_after_a_failed_attempt(self):
        hook = self.hook(requests=1)
        self.before(hook, request())
        self.attempt_fails(hook)
        self.after(hook, 1)
        self.assertEqual(hook.calls, {})
        self.refused(self.before(hook, request(call="c2")), 429, "CallerQuotaExceeded")

    def test_counts_each_call_for_its_own_caller_if_the_client_uses_one_id(self):
        hook, ids = self.hook(), []
        hook.store.limits["library/branch-south"] = hook.store.limits[CUSTOMER]
        for caller, customer in (("reader-1", CUSTOMER), ("reader-2", CUSTOMER), ("reader-1", "library/branch-south")):
            self.before(hook, request(caller, customer))
            ids.append(self.ids["c1"])
        # The first call is successful first, and the second call has no success.
        self.after(hook, 1, ids[0])
        self.after(hook, 3, ids[2])
        self.assertEqual({k[:2]: v for k, v in hook.store.uses.items()}, {
            (CUSTOMER, "reader-1"): {"requests": 1, "spend": 1},
            ("library/branch-south", "reader-1"): {"requests": 1, "spend": 3}})
        self.assertEqual(list(hook.calls), [ids[1]])

    def test_a_call_with_no_logging_object_gets_an_id(self):
        hook, data = self.hook(), request()
        del data["litellm_logging_obj"]
        asyncio.run(hook.async_pre_call_hook(None, None, data, "completion"))
        self.assertEqual(list(hook.calls), [data["litellm_call_id"]])
        self.assertNotEqual(data["litellm_call_id"], "c1")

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
        self.assertEqual(list(hook.calls), [self.ids["new"]])

    def fails(self, hook, call="c1"):
        asyncio.run(hook.async_post_call_failure_hook({"litellm_call_id": self.ids[call]}, RuntimeError(), None))

    def test_failed_calls_do_not_stay(self):
        hook = self.hook()
        with mock.patch.multiple(self.module, OPEN=2, FAILED=3):
            for n in range(20):
                self.assertIsInstance(self.before(hook, request(call=str(n))), dict)
                self.fails(hook, str(n))
                self.assertEqual((hook.calls, dict(hook.open)), ({}, {}))
                self.assertLessEqual(len(hook.failed), 3)
        with mock.patch.object(self.module.time, "monotonic", return_value=self.module.time.monotonic() + 61):
            self.before(hook, request(call="new"))
        self.assertEqual(hook.failed, {})
        self.assertEqual(hook.store.uses, {})

    def test_counts_a_success_that_comes_after_the_failure_hook(self):
        hook = self.hook(requests=1)
        self.before(hook, request())
        self.fails(hook)
        self.after(hook, 1)
        self.assertEqual(hook.failed, {})
        self.refused(self.before(hook, request(call="c2")), 429, "CallerQuotaExceeded")

    def test_a_customer_has_a_maximum_of_calls_with_no_result(self):
        hook = self.hook()
        hook.store.limits["library/branch-south"] = hook.store.limits[CUSTOMER]
        with mock.patch.object(self.module, "OPEN", 2):
            for n in range(2):
                self.before(hook, request(call=str(n)))
            self.refused(self.before(hook, request(call="2")), 429, "CallerCallsOpen")
            self.assertEqual(len(hook.calls), 2)
            self.assertIsInstance(self.before(hook, request(customer="library/branch-south", call="south")), dict)
            self.after(hook, 1, "0")
            self.assertIsInstance(self.before(hook, request(call="3")), dict)
            with mock.patch.object(self.module.time, "monotonic", return_value=self.module.time.monotonic() + 3601):
                self.assertIsInstance(self.before(hook, request(call="4")), dict)
            self.assertEqual(dict(hook.open), {CUSTOMER: 1})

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
