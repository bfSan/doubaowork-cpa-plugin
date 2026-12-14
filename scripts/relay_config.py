"""Create a private CPA v8 configuration; never start a service or edit production."""

import argparse
import getpass
import json
import os
from pathlib import Path
import re
import secrets
import sys

ALIAS = "ark-doubao-seed"
BASE = "https://ark.cn-beijing.volces.com/api/v3"


def create(root, count, *, model=None, key=None):
    if not 1 <= count <= 100:
        raise ValueError("Invalid client count")
    if model is not None:
        if not re.fullmatch(r"(?:doubao-|ep-)[A-Za-z0-9._-]{1,120}", model):
            raise ValueError("Expected an enabled Doubao model or endpoint ID")
        if not re.fullmatch(r"[!-~]{16,512}", key or ""):
            raise ValueError("Invalid Ark API key")
    elif key is not None:
        raise ValueError("Work must not use an Ark API key")
    root = root.resolve()
    root.mkdir(mode=0o700, exist_ok=False)
    (root / "auths").mkdir(mode=0o700)
    clients = ["sk-" + secrets.token_urlsafe(32) for _ in range(count)]
    cfg = {
        "config-version": 8,
        "server": {"host": "127.0.0.1", "port": 18317, "commercial-mode": True,
                   "discovery": {"enabled": False}},
        "management": {"allow-remote": False, "disable-control-panel": True,
                       "disable-auto-update-panel": True},
        "access": {"api-keys": clients},
        "oauth": {"auth-dir": str(root / "auths")},
        "routing": {"retry": {"request-retry": 0, "max-retry-credentials": 1,
                              "max-retry-interval": 0}},
        "requests": {"streaming": {"bootstrap-retries": 0}},
        "plugins": {"enabled": False},
        "observability": {"logs": {"logging-to-file": False, "request-log": False, "debug": False}},
    }
    # JSON is a YAML subset. No string interpolation of secrets or shell commands.
    def write(name, data):
        with (root / name).open("x", encoding="utf8") as f:
            os.fchmod(f.fileno(), 0o600)
            f.write(data + "\n")

    if model is None:
        (root / "plugins").mkdir(mode=0o700)
        (root / "state").mkdir(mode=0o700)
        admin = secrets.token_urlsafe(32)
        write("admin.key", admin)
        cfg["management"]["secret-key"] = admin
        cfg["routing"].update({"session-affinity": True, "session-affinity-rebind-on": "never"})
        cfg["plugins"] = {
            "enabled": True, "dir": str(root / "plugins"),
            "configs": {"doubaowork": {
                "enabled": True, "max_concurrency": 1, "state_dir": str(root / "state"),
                "persist_conversations": True,
            }},
        }
    else:
        cfg["api-keys"] = {"openai-compatibility": [{
            "name": "ark-doubao", "base-url": BASE, "request-retry": 0,
            "keys": [{"api-key": key}],
            "models": [{"name": model, "alias": ALIAS, "input-modalities": ["text"]}],
        }]}
    write("config.yaml", json.dumps(cfg, indent=2))
    for n, token in enumerate(clients, 1):
        write(f"client-{n}.key", token)


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path, help="New private directory, must not exist")
    parser.add_argument("clients", type=int, help="Number of separate client keys (1–100)")
    parser.add_argument("--ark-model", help="Configure paid Ark ONLY, instead of the Work plugin")
    args = parser.parse_args()
    key = os.environ.get("ARK_API_KEY") if args.ark_model is not None else None
    if args.ark_model is not None and not key:
        if not sys.stdin.isatty():
            sys.exit("ARK_API_KEY is required for non-interactive use")
        key = getpass.getpass("Ark API key (not echoed): ")
    try:
        create(args.directory, args.clients, model=args.ark_model, key=key)
    except (OSError, ValueError) as exc:
        sys.exit(str(exc))
    route = ALIAS if args.ark_model else "doubaowork (plugin and account required; encrypted chat cursors, 7-day idle limit)"
    print(f"CPA config ready (not started). Route: {route}. Only share one client-N.key per client.")
