"""Minimal stdio MCP smoke test for one trusted Git repository. Python 3.10+."""
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import sys

ROOT = Path(sys.argv[1]).resolve(strict=True)
GIT = shutil.which("git")
if not GIT or not (ROOT / ".git").exists() or ROOT in (Path("/"), Path.home()):
    sys.exit("Expected git in PATH and an explicit trusted repository root")
TOOL = {"name": "workspace_probe", "description": "Read Git branch and count changed tracked paths. No untracked files. Returns a fresh receipt.",
        "inputSchema": {"type": "object", "properties": {}, "additionalProperties": False}}
VERSIONS = ("2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25")

def probe():
    def git(*args):
        return subprocess.run([GIT, "--no-optional-locks", "-c", "core.fsmonitor=false",
                               "-c", "core.untrackedCache=false", *args],
                              cwd=ROOT, env={"PATH": os.defpath, "GIT_CONFIG_NOSYSTEM": "1",
                                             "GIT_CONFIG_GLOBAL": os.devnull, "LC_ALL": "C"},
                              stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                              stderr=subprocess.DEVNULL, timeout=5, check=True).stdout
    branch = git("rev-parse", "--abbrev-ref", "HEAD").decode(errors="replace").strip()
    status = git("status", "--porcelain=v1", "-z", "--no-renames", "-uno")
    return {"branch": branch[:128], "tracked_changes": status.count(b"\0"),
            "receipt": secrets.token_hex(6)}

def respond(req):
    if "id" not in req:
        return
    out = {"jsonrpc": "2.0", "id": req["id"]}
    method, p = req.get("method"), req.get("params") or {}
    if method == "initialize":
        v = p.get("protocolVersion")
        out["result"] = {"protocolVersion": v if v in VERSIONS else VERSIONS[-1],
                         "capabilities": {"tools": {}},
                         "serverInfo": {"name": "workspace-probe", "version": "0.1.0"}}
    elif method == "ping":
        out["result"] = {}
    elif method == "tools/list":
        out["result"] = {"tools": [TOOL]}
    elif method == "tools/call":
        if p.get("name") != TOOL["name"] or p.get("arguments", {}) != {}:
            out["error"] = {"code": -32602, "message": "Expected workspace_probe with {}"}
        else:
            try:
                data, failed = json.dumps(probe()), False
            except (OSError, subprocess.SubprocessError):
                data, failed = "Git failed or timed out. Check first commit and permissions.", True
            out["result"] = {"content": [{"type": "text", "text": data}], "isError": failed}
    else:
        out["error"] = {"code": -32601, "message": "Unsupported method"}
    print(json.dumps(out), flush=True)

if __name__ == "__main__":
    for line in sys.stdin:
        try:
            respond(json.loads(line))
        except (ValueError, TypeError, AttributeError):
            print("Malformed MCP input", file=sys.stderr)
