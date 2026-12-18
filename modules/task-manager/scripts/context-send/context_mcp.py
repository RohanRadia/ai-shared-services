"""Minimal MCP-over-HTTP client for the personal context layer.

Never prints or logs the token. Uses only the Python standard library.
Configuration precedence:
  1. Env vars: TM_MCP_ENDPOINT, TM_DRAFTER_TOKEN_FILE, TM_CONFIG
  2. config.json (checked in script dir, parent dirs, and playbooks/config.json)
  3. Generic defaults (https://context-mcp-example.run.app/mcp, ~/.mcp-token-drafter)
"""
import json, os, socket, time, urllib.request, urllib.error

HERE = os.path.dirname(os.path.abspath(__file__))
DEFAULT_URL = "https://context-mcp-example.run.app/mcp"
DEFAULT_TOKEN_FILE = os.path.expanduser("~/.mcp-token-drafter")
PROTOCOL = "2025-06-18"


def _load_config():
    candidates = [
        os.environ.get("TM_CONFIG"),
        os.path.join(HERE, "config.json"),
        os.path.join(os.path.dirname(HERE), "config.json"),
        os.path.join(os.path.dirname(os.path.dirname(HERE)), "config.json"),
        os.path.join(os.path.dirname(os.path.dirname(HERE)), "playbooks", "config.json"),
    ]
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


_CFG = _load_config()
_CTX = _CFG.get("contextLayer") or {}
URL = os.environ.get("TM_MCP_ENDPOINT") or _CTX.get("mcpEndpoint") or DEFAULT_URL
TOKEN_FILE = os.path.expanduser(os.environ.get("TM_DRAFTER_TOKEN_FILE") or _CTX.get("drafterTokenFile") or DEFAULT_TOKEN_FILE)


class Timeout(Exception):
    pass


class MCPError(Exception):
    pass


class Client:
    def __init__(self, name="assistant-context-send", url=None, token_file=None):
        self.url = url or URL
        self.tok = open(os.path.expanduser(token_file or TOKEN_FILE)).read().strip()
        self.sid = None
        self.name = name
        self.timings = {}

    def _post(self, obj, timeout):
        h = {
            "Authorization": "Bearer " + self.tok,
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
            "MCP-Protocol-Version": PROTOCOL,
        }
        if self.sid:
            h["Mcp-Session-Id"] = self.sid
        req = urllib.request.Request(self.url, data=json.dumps(obj).encode(), headers=h, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=timeout) as r:
                return r.status, r.headers, r.read().decode()
        except urllib.error.HTTPError as e:
            return e.code, e.headers, e.read().decode()
        except (socket.timeout, TimeoutError) as e:
            raise Timeout(str(e) or "timed out")
        except urllib.error.URLError as e:
            if isinstance(e.reason, (socket.timeout, TimeoutError)):
                raise Timeout("timed out")
            raise MCPError("network error: %s" % e.reason)

    @staticmethod
    def _parse(body):
        b = body.strip()
        if not b:
            return None
        if "data:" in b:
            b = "\n".join(l[5:].strip() for l in b.splitlines() if l.startswith("data:"))
        try:
            return json.loads(b)
        except Exception:
            return b

    def connect(self, timeout=30):
        t0 = time.monotonic()
        st, hd, body = self._post({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {
            "protocolVersion": PROTOCOL, "capabilities": {},
            "clientInfo": {"name": self.name, "version": "1"}}}, timeout)
        if st != 200:
            raise MCPError("initialize failed: HTTP %s" % st)
        self.sid = hd.get("Mcp-Session-Id")
        self._post({"jsonrpc": "2.0", "method": "notifications/initialized"}, timeout)
        self.timings["connect_s"] = round(time.monotonic() - t0, 3)

    def call(self, tool, args, timeout=60):
        """Call a tool. Returns (http_status, result_dict_or_raw, is_error)."""
        st, hd, body = self._post({"jsonrpc": "2.0", "id": 9, "method": "tools/call",
                                   "params": {"name": tool, "arguments": args}}, timeout)
        j = self._parse(body)
        if not isinstance(j, dict):
            return st, {"error": "http_%s" % st, "raw": str(j)[:500]}, True
        if "error" in j:
            return st, {"error": "jsonrpc_error", "detail": j["error"]}, True
        res = j.get("result", {})
        out = res.get("structuredContent")
        if out is None:
            try:
                out = json.loads(res["content"][0]["text"])
            except Exception:
                out = {"raw": res}
        return st, out, bool(res.get("isError")) or st >= 400
