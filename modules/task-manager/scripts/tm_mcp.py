#!/usr/bin/env python3
"""tm_mcp.py - shared minimal MCP client and runtime config loader for Task Manager helper scripts.

Data access only; no judgement. Stdlib only. Never prints or logs tokens.
Used by fetch_changes.py, recheck.py, sent_check.py, probe_tools.py, delta_gate.py.

Configuration precedence (highest to lowest):
  1. Environment variables: TM_CONFIG, TM_MCP_ENDPOINT, TM_READ_TOKEN_FILE,
     TM_DRAFTER_TOKEN_FILE, TM_TIMEZONE, TM_OWNER_NAMES, TM_STATE_BACKUP_DIR
  2. config.json (checked in script dir, parent dir, ../playbooks/config.json)
  3. Clean generic defaults (https://context-mcp-example.run.app/mcp, ~/.mcp-token-read, UTC)

Retry policy: network errors, empty/non-JSON bodies, HTTP 5xx and HTTP 429 are retried with
exponential backoff (honours Retry-After on 429). 401/403 and schema errors are not retried.

If a call fails with a schema/argument error, refresh the tool note:
    python3 probe_tools.py     (rewrites TOOLS.md)
"""
import json, os, threading, time, urllib.request, urllib.error

HERE = os.path.dirname(os.path.abspath(__file__))
DEFAULT_ENDPOINT = "https://context-mcp-example.run.app/mcp"
DEFAULT_READ_TOKEN_FILE = os.path.expanduser("~/.mcp-token-read")
DEFAULT_DRAFTER_TOKEN_FILE = os.path.expanduser("~/.mcp-token-drafter")
DEFAULT_TIMEZONE = "UTC"


def load_runtime_config(config_path=None):
    """Load config.json if present from an explicit path, TM_CONFIG, or standard relative locations."""
    candidates = []
    if config_path:
        candidates.append(config_path)
    env_cfg = os.environ.get("TM_CONFIG")
    if env_cfg:
        candidates.append(env_cfg)
    candidates.extend([
        os.path.join(HERE, "config.json"),
        os.path.join(os.path.dirname(HERE), "config.json"),
        os.path.join(os.path.dirname(HERE), "playbooks", "config.json"),
    ])
    for p in candidates:
        if not p:
            continue
        try:
            with open(p) as f:
                data = json.load(f)
            if isinstance(data, dict):
                return data
        except (OSError, ValueError):
            continue
    return {}


def _owner_names_from(cfg):
    env_names = os.environ.get("TM_OWNER_NAMES")
    if env_names:
        raw = [x.strip() for x in env_names.split(",")]
    else:
        raw = []
        if isinstance(cfg.get("ownerNames"), list):
            raw.extend(str(x).strip() for x in cfg["ownerNames"] if x)
        if isinstance(cfg.get("ownerName"), str) and cfg["ownerName"].strip():
            raw.append(cfg["ownerName"].strip())
    return {n.lower() for n in raw if n and n.lower() not in ("your name", "owner", "your full name")}


def resolve_settings(config_path=None):
    cfg = load_runtime_config(config_path)
    ctx = cfg.get("contextLayer") or {}
    endpoint = os.environ.get("TM_MCP_ENDPOINT") or ctx.get("mcpEndpoint") or DEFAULT_ENDPOINT
    read_token = os.path.expanduser(os.environ.get("TM_READ_TOKEN_FILE") or ctx.get("tokenFile") or DEFAULT_READ_TOKEN_FILE)
    drafter_token = os.path.expanduser(os.environ.get("TM_DRAFTER_TOKEN_FILE") or ctx.get("drafterTokenFile") or DEFAULT_DRAFTER_TOKEN_FILE)
    tz = os.environ.get("TM_TIMEZONE") or cfg.get("timezone") or DEFAULT_TIMEZONE
    backup_dir = os.environ.get("TM_STATE_BACKUP_DIR") or cfg.get("stateBackupDir") or ""
    owner_names = _owner_names_from(cfg)
    return {
        "config": cfg,
        "endpoint": endpoint,
        "read_token_file": read_token,
        "drafter_token_file": drafter_token,
        "timezone": tz,
        "state_backup_dir": backup_dir,
        "owner_names": owner_names,
    }


_SETTINGS = resolve_settings()
CONFIG = _SETTINGS["config"]
ENDPOINT = _SETTINGS["endpoint"]
READ_TOKEN_FILE = _SETTINGS["read_token_file"]
DRAFTER_TOKEN_FILE = _SETTINGS["drafter_token_file"]
TIMEZONE = _SETTINGS["timezone"]
STATE_BACKUP_DIR = _SETTINGS["state_backup_dir"]
OWNER_NAMES = _SETTINGS["owner_names"]

SLEEP = time.sleep            # replaced in self-tests so backoff does not wait
# Server rate limit: burst of ~35 calls, then roughly 1-2.5 calls/s sustained before HTTP 429.
# A client-side token bucket avoids most 429s. Override with TM_MCP_RATE="burst,per_second".
_RATE = [float(x) for x in os.environ.get("TM_MCP_RATE", "20,2.0").split(",")]
_bucket = {"tokens": _RATE[0], "t": time.time()}
_lock = threading.Lock()


def _throttle():
    while True:
        with _lock:
            now = time.time()
            _bucket["tokens"] = min(_RATE[0], _bucket["tokens"] + (now - _bucket["t"]) * _RATE[1]); _bucket["t"] = now
            if _bucket["tokens"] >= 1:
                _bucket["tokens"] -= 1
                return
            wait = (1 - _bucket["tokens"]) / _RATE[1]
        SLEEP(wait)


def _drain():
    with _lock:
        _bucket["tokens"] = 0.0; _bucket["t"] = time.time()


_TEST_POST = None             # self-test hook: fn(body_bytes) -> raw response text (may raise HTTPError)


class McpError(Exception):
    """kind: auth | schema | tool | http | network | parse"""
    def __init__(self, kind, msg, retryable=False):
        super().__init__(msg)
        self.kind, self.retryable = kind, retryable
        self.not_found = False


def _read_token(path):
    with open(path) as f:
        return f.read().strip()


def _decode(raw):
    raw = raw.strip()
    if raw.startswith(("event:", "data:", "id:")):
        parts = [l[5:].strip() for l in raw.splitlines() if l.startswith("data:")]
        raw = parts[-1] if parts else raw
    if not raw:
        raise McpError("parse", "empty response body", retryable=True)
    try:
        return json.loads(raw)
    except ValueError:
        raise McpError("parse", "non-JSON response", retryable=True)


def rpc(method, params=None, token_file=None, timeout=20, retries=4, backoff=1.0):
    """One JSON-RPC call with retry and exponential backoff. Returns the 'result' object."""
    if token_file is None:
        token_file = READ_TOKEN_FILE
    payload = {"jsonrpc": "2.0", "id": 1, "method": method}
    if params is not None:
        payload["params"] = params
    body = json.dumps(payload).encode()
    last, wait_hint = None, None
    for attempt in range(max(1, retries)):
        wait_hint = None
        try:
            if _TEST_POST is not None:
                raw = _TEST_POST(body)
            else:
                _throttle()
                tok = _read_token(token_file)
                req = urllib.request.Request(ENDPOINT, data=body, headers={
                    "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
                    "Authorization": "Bearer " + tok})
                raw = urllib.request.urlopen(req, timeout=timeout).read().decode("utf-8", "replace")
            r = _decode(raw)
            if "error" in r:
                msg = str(r["error"])[:200]
                kind = "schema" if any(k in msg.lower() for k in ("invalid", "unknown tool", "required", "schema", "additional")) else "tool"
                raise McpError(kind, "rpc error: " + msg)
            return r["result"]
        except McpError as e:
            last = e
            if not e.retryable:
                raise
        except urllib.error.HTTPError as e:
            if e.code in (401, 403):
                raise McpError("auth", "HTTP %d (auth failed; check token file)" % e.code)
            last = McpError("http", "HTTP %d" % e.code, retryable=(e.code >= 500 or e.code == 429))
            if not last.retryable:
                raise last
            if e.code == 429:
                _drain()
                try:
                    hint = float(e.headers.get("Retry-After")) if e.headers and e.headers.get("Retry-After") else 2.0
                except (TypeError, ValueError):
                    hint = 2.0
                wait_hint = min(hint, 2.0 * (2 ** attempt))   # observed recovery ~1-2s even when Retry-After says 60
        except FileNotFoundError:
            raise McpError("auth", "token file missing")
        except Exception as e:
            last = McpError("network", "%s: %s" % (type(e).__name__, str(e)[:100]), retryable=True)
        if attempt < retries - 1:
            SLEEP(min(30.0, wait_hint if wait_hint is not None else backoff * (2 ** attempt)))
    raise last


def call_tool(name, args, token_file=None, **kw):
    """tools/call; returns parsed JSON of the first text content (or the raw string if not JSON).
    Raises McpError for isError results; e.not_found is True for not-found/deleted style errors."""
    res = rpc("tools/call", {"name": name, "arguments": args}, token_file=token_file, **kw)
    content = res.get("content") or []
    text = content[0].get("text", "") if content and isinstance(content[0], dict) else ""
    if res.get("isError"):
        low = text.lower()
        kind = "schema" if any(k in low for k in ("unexpected additional", "additional properties", "unknown argument", "missing properties", "required")) else "tool"
        e = McpError(kind, text[:300])
        e.not_found = ("not found" in low or "no such" in low or "does not exist" in low or "deleted" in low)
        raise e
    try:
        return json.loads(text)
    except ValueError:
        return text
