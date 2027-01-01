"""Tests of the caller key hook of the bundled gateway (config/gateway/koodam_caller_key.py)."""
import asyncio
import importlib.util
import json
import os
import pathlib
import sys
import types
import unittest
from unittest import mock

HOOK = pathlib.Path(__file__).resolve().parent.parent / "config" / "gateway" / "koodam_caller_key.py"
CHART_COPY = HOOK.parent.parent.parent / "charts" / "koodam" / "files" / "litellm-caller-key-hook.py"


class HTTPError(Exception):
    def __init__(self, status_code, detail):
        super().__init__(detail)
        self.status_code, self.detail = status_code, detail


def load(env):
    """Load the hook with stand-ins for the 2 modules that only the gateway image has."""
    fastapi = types.ModuleType("fastapi")
    fastapi.HTTPException = HTTPError
    logger = types.ModuleType("litellm.integrations.custom_logger")
    logger.CustomLogger = type("CustomLogger", (), {})
    modules = {"fastapi": fastapi, "litellm": types.ModuleType("litellm"),
               "litellm.integrations": types.ModuleType("litellm.integrations"),
               "litellm.integrations.custom_logger": logger}
    spec = importlib.util.spec_from_file_location("koodam_caller_key_under_test", HOOK)
    module = importlib.util.module_from_spec(spec)
    with mock.patch.dict(sys.modules, modules), mock.patch.dict(os.environ, env, clear=True):
        spec.loader.exec_module(module)
    return module


def call(module, data):
    try:
        return asyncio.run(module.handler.async_pre_call_hook(None, None, data, "completion"))
    except HTTPError as err:
        return err


def request(model="chat", sealed="sealed-value", provider="openai", **body):
    headers = {"content-type": "application/json"}
    if sealed:
        headers["koodam-sealed-key"] = sealed
    if provider:
        headers["Koodam-Key-Provider"] = provider
    return {"model": model, "proxy_server_request": {"headers": headers},
            "metadata": {"headers": dict(headers)},
            "secret_fields": types.SimpleNamespace(raw_headers=dict(headers)), **body}


class CallerKeyHookTest(unittest.TestCase):
    ENV = {"KOODAM_CALLER_KEY_ROUTES": json.dumps({"chat": "openai", "other": "anthropic"})}

    def test_sends_the_call_to_the_relay(self):
        data = request(api_key="k", api_base="https://elsewhere.example", base_url="x", fallbacks=["chat"],
                       context_window_fallbacks=[{"chat": ["chat"]}], content_policy_fallbacks=[],
                       router_settings_override={"fallbacks": ["chat"]},
                       extra_headers={"authorization": "x"})
        got = call(load(self.ENV), data)
        self.assertEqual(got["model"], "caller/chat")
        self.assertEqual(got.pop("extra_headers"), {"koodam-sealed-key": "sealed-value"})
        for name in ("api_key", "api_base", "base_url", "fallbacks", "context_window_fallbacks",
                     "content_policy_fallbacks", "router_settings_override"):
            self.assertNotIn(name, got)
        self.assertNotIn("sealed-value", repr(got))

    def test_changes_no_call_without_a_caller_key(self):
        data = request(sealed=None, provider=None, api_base="x", fallbacks=["other", {"model": "chat"}])
        before = repr(data)
        self.assertEqual(repr(call(load(self.ENV), data)), before)

    def test_refuses_a_call_that_names_a_caller_entry(self):
        deep = ["chat"]
        for _ in range(40):
            deep = [deep]
        for body in ({"model": "caller/chat"}, {"model": "chat, caller/chat"}, {"model": ["chat", "caller/chat"]},
                     {"fallbacks": ["caller/chat"]}, {"fallbacks": [{"model": "caller/chat"}]},
                     {"context_window_fallbacks": [{"chat": ["caller/chat"]}]},
                     {"content_policy_fallbacks": [{"caller/chat": ["chat"]}]},
                     {"router_settings_override": {"fallbacks": [{"chat": ["caller/chat"]}]}}, {"fallbacks": deep}):
            for key in ({}, {"sealed": None, "provider": None}):
                with self.subTest(body=body, key=key):
                    err = call(load(self.ENV), request(**key, **body))
                    self.assertIsInstance(err, HTTPError)
                    self.assertEqual(err.status_code, 403)
                    self.assertTrue(err.detail["error"].startswith("CallerKeyNotAllowed: "))

    def test_refusals(self):
        for reason, data in (
                ("CallerKeyNotAllowed", request(model="not-listed")),
                ("CallerKeyNotAllowed", request(model=["chat"])),
                ("CallerKeyNotAllowed", request(model="caller/chat")),
                ("CallerKeyProviderMismatch", request(model="other")),
                ("CallerKeyInvalid", request(provider=None)),
                ("CallerKeyInvalid", request(sealed=None))):
            with self.subTest(reason=reason, model=data["model"]):
                err = call(load(self.ENV), data)
                self.assertIsInstance(err, HTTPError)
                self.assertEqual(err.status_code, 403)
                self.assertTrue(err.detail["error"].startswith(reason + ": "))
                self.assertNotIn("sealed-value", str(err))

    def test_routes_must_be_correct(self):
        for text in ("[]", '{"a": 1}', '{"a": ""}', "x"):
            with self.subTest(text=text), self.assertRaises(ValueError):
                load({"KOODAM_CALLER_KEY_ROUTES": text})

    def test_chart_has_the_same_file(self):
        self.assertEqual(HOOK.read_bytes(), CHART_COPY.read_bytes())


if __name__ == "__main__":
    unittest.main()
