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
"""The caller key hook of the bundled LiteLLM gateway.

The egress proxy seals the provider key of a caller and gives the name of its provider. This hook
examines if the model route permits this provider. Then it selects the model entry caller/<model>,
which has the address of the relay and no key of the operator. docs/gateway.md has the rules.
"""
import json
import os

from fastapi import HTTPException
from litellm.integrations.custom_logger import CustomLogger

SEALED = "koodam-sealed-key"
PROVIDER = "koodam-key-provider"
ENTRY = "caller/"
# The fields of a request that can name a different model for a second try.
FALLBACKS = ("fallbacks", "context_window_fallbacks", "content_policy_fallbacks", "router_settings_override")


def load_routes(text):
    """Give back the provider name of each model route in a JSON object of strings."""
    routes = json.loads(text or "{}")
    if not isinstance(routes, dict) or not all(isinstance(v, str) and v for v in routes.values()):
        raise ValueError("KOODAM_CALLER_KEY_ROUTES is not a JSON object of strings")
    return routes


ROUTES = load_routes(os.environ.get("KOODAM_CALLER_KEY_ROUTES", ""))


def refuse(reason):
    raise HTTPException(status_code=403, detail={"error": reason + ": the gateway cannot use the key of the caller."})


def header(headers, name):
    return [v for k, v in headers.items() if isinstance(k, str) and k.lower() == name]


def names_entry(value, depth=0):
    """Tell if a model field names a model entry for caller keys. Too many levels count as yes."""
    if isinstance(value, str):
        # The gateway also accepts a list of models with commas.
        return any(name.strip().startswith(ENTRY) for name in value.split(","))
    if depth > 16:
        return True
    if isinstance(value, dict):
        value = [*value.keys(), *value.values()]
    return isinstance(value, (list, tuple)) and any(names_entry(v, depth + 1) for v in value)


def remove(item, depth=0):
    """Remove the sealed key from each copy of the headers in the request data."""
    if isinstance(item, dict):
        for key in [k for k in item if isinstance(k, str) and k.lower() == SEALED]:
            del item[key]
        if depth < 4:
            for value in item.values():
                remove(value, depth + 1)


class CallerKeyHook(CustomLogger):
    """Send a call with a sealed key to the relay, or refuse it."""

    async def async_pre_call_hook(self, user_api_key_dict, cache, data, call_type):
        if not isinstance(data, dict):
            return data
        # Only this hook selects an entry for caller keys. A client must not name one, because a call
        # with no sealed key keeps the other fields of the body.
        if any(names_entry(data.get(name)) for name in ("model", *FALLBACKS)):
            refuse("CallerKeyNotAllowed")
        headers = (data.get("proxy_server_request") or {}).get("headers") or {}
        sealed, provider = header(headers, SEALED), header(headers, PROVIDER)
        if not sealed and not provider:
            return data
        if len(sealed) != 1 or len(provider) != 1:
            refuse("CallerKeyInvalid")
        model = data.get("model")
        if not isinstance(model, str) or model not in ROUTES:
            refuse("CallerKeyNotAllowed")
        if ROUTES[model] != provider[0]:
            refuse("CallerKeyProviderMismatch")
        for name in ("proxy_server_request", "metadata", "litellm_metadata"):
            remove(data.get(name))
        remove(getattr(data.get("secret_fields"), "raw_headers", None))
        data["model"] = ENTRY + model
        # The client can send these fields in the body. They must not select a different address,
        # a different key or a different model.
        for name in ("api_key", "api_base", "base_url", "extra_headers", *FALLBACKS):
            data.pop(name, None)
        data["extra_headers"] = {SEALED: sealed[0]}
        return data


handler = CallerKeyHook()
