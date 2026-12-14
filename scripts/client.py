"""Small, non-retrying example client for a private local CPA. Default: list models."""

import argparse
import http.client
import json
from pathlib import Path
import secrets
import sys


def request(port, key, path, body=None, session=None):
    headers = {"Authorization": "Bearer " + key, "Content-Type": "application/json"}
    if session:
        headers["X-Session-Id"] = session
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=180)
    try:
        conn.request("POST" if body else "GET", path, json.dumps(body) if body else None, headers)
        response = conn.getresponse()
        if response.status != 200:
            sys.exit(f"CPA HTTP {response.status}; stopped without retrying.")
        return json.loads(response.read(8 << 20))
    except (OSError, ValueError, http.client.HTTPException):
        sys.exit("No valid CPA response; delivery uncertain. Do not automatically resend.")
    finally:
        conn.close()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("client_key", type=Path, help="One client-N.key, never the upstream or admin key")
    parser.add_argument("--port", type=int, default=18317)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--create-work-chat", metavar="MODEL", help="Allow a saved, potentially visible Work chat")
    mode.add_argument("--ark-chat", action="store_true", help="Use the separately configured paid Ark model")
    args = parser.parse_args()
    key = args.client_key.read_text().strip()
    if not key.startswith("sk-") or len(key) != 46 or any(ch.isspace() for ch in key):
        sys.exit("Expected a client key from relay_config.py")
    models = {m["id"]: m.get("owned_by") for m in request(args.port, key, "/v1/models")["data"]}
    model = "ark-doubao-seed" if args.ark_chat else args.create_work_chat
    if model is None:
        for name, provider in sorted(models.items()):
            print(name, provider)
        return
    if model not in models or (args.create_work_chat and models[model] != "doubaowork"):
        sys.exit("Model missing or not a Work model. Check CPA routing and access.")
    session = secrets.token_hex(16) if args.create_work_chat else None
    print("将创建可能在侧栏可见的 Work 会话，消耗账号额度。" if session else "使用独立的方舟计费接口。")
    turns = []
    while True:
        try:
            text = input("你（空行退出）：")
        except EOFError:
            return
        if not text:
            return
        turns.append({"role": "user", "content": text})
        payload = {"model": model, "messages": turns}
        if session and len(turns) == 1:
            payload["store"] = True
        data = request(args.port, key, "/v1/chat/completions", payload, session)
        choice = data["choices"][0]
        reply = choice["message"].get("content")
        if choice.get("finish_reason") != "stop" or not isinstance(reply, str) or not reply:
            sys.exit("Incomplete text answer. Stopped.")
        print("豆包：", reply)
        turns.append({"role": "assistant", "content": reply})


if __name__ == "__main__":
    main()
