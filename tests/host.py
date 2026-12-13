"""CPA v8 integration tests. Only synthetic credentials. All outgoing requests
terminate on a local fixture; no upstream, machine-wide CA or plugin test flags.
Run: python3 tests/host.py /path/to/cli-proxy-api /path/to/doubaowork.so
       /path/to/key-model-access.so /path/to/omc-doubaowork-oauth.so
"""

import contextlib
import hashlib
import http.client
import http.server
import json
import os
import pathlib
import secrets
import shutil
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse

import yaml

Path = pathlib.Path
os.umask(0o077)
BASE = "/v0/management/plugins/doubaowork/"
PANEL = "/v0/resource/plugins/doubaowork/panel"
OLD = "omc-doubaowork-oauth"
NEW = "doubaowork"
MODEL = "doubao-auto"
CHAT = "/v1/chat/completions"
RESPONSE = "/v1/responses"
CLAUDE = "/v1/messages"
HOST = "127.0.0.1"


def digest(s):
    return hashlib.sha256(s.encode()).hexdigest()


def temporary_port():
    with socket.socket() as sock:
        sock.bind((HOST, 0))
        return sock.getsockname()[1]


def emit(label, **facts):
    print(label, json.dumps(facts, sort_keys=True), flush=True)


def sample(uid="fixture-1"):
    return {
        "type": NEW,
        "uid": uid,
        "device_id": "synthetic-device",
        "install_id": "synthetic-install",
        "email": "Synthetic account",
        "oauth_provider": NEW,
        "bot_id": "synthetic-bot",
        "name": "Synthetic account",
        "session_expires": int(time.time()) + 864000,
        "cookies": [
            {
                "name": "sessionid",
                "value": "fixture-" + uid,
                "secure": True,
                "domain": ".doubao.com",
                "path": "/",
                "expires": int(time.time()) + 864000,
            }
        ],
        "note": "keep synthetic marker",
        "custom": {"counter": 40},
        "disabled": False,
    }


def catalog():
    options = [
        {
            "model_item_key": key,
            "item_id": 9 if key == "9" else 10001,
            "name": name,
            "conversation_mode_list": ["office"],
            "model_extra_params": {"total_window_size": "256000"},
            "reasoning_effort_config": {
                "default_level": 4,
                "option_list": [{"level": 3}, {"level": 4}],
            },
        }
        for key, name in [("9", "自动"), ("person-glm-5-4", "GLM 5.4")]
    ]
    mode = {
        "mode_id": 3,
        "agent_mode": 1,
        "default_conversation_mode": "office",
        "model_list": {"item_list": options},
    }
    return {
        "entry_list": [
            {
                "action_type": 11,
                "active_switch_conf": {
                    "menu_conf_v2": {"mode_list": {"item_list": [mode]}}
                },
            }
        ]
    }


class Fixture(http.server.BaseHTTPRequestHandler):
    """Closed local HTTPS fixture for a single host. Never forwards traffic."""

    def log_message(self, *args):
        pass

    def do_CONNECT(self):
        if self.path != "www.doubao.com:443" or self.client_address[0] != HOST:
            category = next(
                (
                    k
                    for k in (
                        "github.com",
                        "githubusercontent.com",
                        "doubao.com",
                        "googleapis.com",
                        "modelscope.cn",
                    )
                    if self.path.split(":")[0].endswith(k)
                ),
                "unrelated",
            )
            self.server.blocked[category] = self.server.blocked.get(category, 0) + 1
            self.send_error(403)
            return
        self.send_response(200)
        self.end_headers()
        with self.server.tls.wrap_socket(self.connection, server_side=True) as stream:
            Stub(stream, self.client_address, self.server)
        self.close_connection = True


class Stub(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        path = urllib.parse.urlsplit(self.path).path
        size = int(self.headers.get("content-length", 0))
        if not 0 <= size <= 500000 or not self.headers.get("cookie", "").startswith(
            "sessionid=fixture-"
        ):
            self.server.unknown += 1
            self.send_error(403)
            return
        raw = self.rfile.read(size)
        typ = "application/json"
        status = 200
        data = {}
        if path.endswith("/brief_list"):
            self.server.catalogs += 1
            data = catalog()
        elif path.endswith("/quota/summary/"):
            data = {
                "quota_remaining_amount": "2048",
                "window_limit_section": {
                    "window_limit_groups": [
                        {
                            "feature_group": "monthly_quota",
                            "feature_group_name": "Subscription",
                            "window_limits": [
                                {"total_amount": "4096", "used_amount": "2048"}
                            ],
                        }
                    ]
                },
            }
        elif path.endswith("/subscription/overview/"):
            data = {"current_subscription": {"display": {"short_name": "Sample"}}}
        elif path.endswith("/card/list/"):
            data = {"cards": []}
        elif path.endswith("/landing/checkin"):
            self.server.checkins += 1
            data = {"checked_in": True}
        elif path == "/im/conversation/batch_del_user_conv":
            self.server.deletes.append(json.loads(raw))
        elif path == "/chat/completion":
            typ = "text/event-stream"
            request = json.loads(raw)
            opt = request["option"]
            meta = request["client_meta"]
            assert (
                opt["agent_mode"] == 1 and opt["model_config"]["model_item_key"] == "9"
            )
            assert opt["need_create_conversation"] and not meta["conversation_id"]
            assert not opt.get("connector_info_list")
            assert meta["local_conversation_id"] not in self.server.histories
            self.server.histories.add(meta["local_conversation_id"])
            text = request["messages"][0]["content_block"][-1]["content"]["text_block"][
                "text"
            ]
            parts = ["SYN", "THETIC_OK"]
            if "USE_LOCAL_FIXTURE" in text and "ANSWER_17" not in text:
                assert "read_number" in text
                parts = [
                    "<doubao_tool_",
                    'call>{"name":"read_number","arguments":{"n":17}}</doubao_tool_call>',
                ]
            if "ANSWER_17" in text:
                assert "tool_call_id" in text
                parts = ["ROUNDTRIP_OK"]
            if "BAD_ARGS" in text:
                parts = [
                    '<doubao_tool_call>{"name":"read_number","arguments":null}</doubao_tool_call>'
                ]
            ack = {"ack_client_meta": {
                "conversation_id": str(38000000000000000 + len(self.server.histories)),
                "local_conversation_id": meta["local_conversation_id"],
            }}
            body = "event: SSE_ACK\r\ndata: " + json.dumps(ack) + "\r\n\r\n"
            body += "".join(
                "event: CHUNK_DELTA\r\ndata: " + json.dumps({"text": x}) + "\r\n\r\n"
                for x in parts
            )
            if "TRUNCATED" not in text:
                body += 'event: SSE_REPLY_END\r\ndata: {"end_type":3}\r\n\r\n'
            body = body.encode()
        else:
            self.server.unknown += 1
            self.send_error(404)
            return
        if typ == "application/json":
            body = json.dumps({"code": 0, "data": data}).encode()
        self.send_response(status)
        self.send_header("Content-Type", typ)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


@contextlib.contextmanager
def fixture(root):
    cert = root / "loopback.pem"
    key = root / "loopback.key"
    subprocess.run(
        [
            "openssl",
            "req",
            "-new",
            "-x509",
            "-nodes",
            "-newkey",
            "rsa:2048",
            "-days",
            "1",
            "-keyout",
            key,
            "-out",
            cert,
            "-subj",
            "/CN=www.doubao.com",
            "-addext",
            "subjectAltName=DNS:www.doubao.com",
        ],
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    with http.server.ThreadingHTTPServer((HOST, 0), Fixture) as stub:
        stub.tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        stub.tls.load_cert_chain(cert, key)
        stub.histories = set()
        stub.deletes = []
        stub.blocked = {}
        stub.unknown = stub.catalogs = stub.checkins = 0
        thread = threading.Thread(target=stub.serve_forever, daemon=True)
        thread.start()
        try:
            yield stub
        finally:
            stub.shutdown()
            thread.join()


class Lab:
    def __init__(self, root, exe, key_plugin=None, fixture_server=None):
        self.root = root
        self.exe = exe
        self.keys = [secrets.token_hex(24) for _ in range(3)]
        self.auths = root / "auths"
        self.auths.mkdir(mode=0o700)
        self.port = temporary_port()
        self.settings = root / "state"
        self.fixture = fixture_server
        self.key_plugin = key_plugin
        self.admin, self.user, self.limited = self.keys

    def call(self, path, body=None, token=None, timeout=20):
        headers = {"Accept-Encoding": "identity", "Content-Type": "application/json"}
        if token is None:
            token = self.admin if path.startswith("/v0/management/") else self.user
        if token:
            headers["Authorization"] = "Bearer " + token
        if path == CLAUDE:
            headers["anthropic-version"] = "2023-06-01"
        conn = http.client.HTTPConnection(HOST, self.port, timeout=timeout)
        try:
            conn.request(
                "GET" if body is None else "POST",
                path,
                None if body is None else json.dumps(body),
                headers,
            )
            r = conn.getresponse()
            return r.status, r.read(2 << 20)
        finally:
            conn.close()

    def api(self, path, body=None, token=None):
        code, b = self.call(path, body, token)
        if code != 200:
            raise RuntimeError("unexpected status %d on %s" % (code, path))
        return json.loads(b)

    def models(self, token=None):
        return sorted(
            (m["id"], m.get("owned_by"))
            for m in self.api("/v1/models", token=token)["data"]
        )

    @contextlib.contextmanager
    def start(self, tag, provider, library, read_only=False):
        r = self.root / tag
        r.mkdir(mode=0o700)
        plugins = r / "plugins"
        plugins.mkdir(mode=0o700)
        shutil.copyfile(library, plugins / (provider + ".so"))
        pc = {provider: {"enabled": True, "max_concurrency": 1}}
        if provider == NEW:
            pc[provider].update(
                {"state_dir": str(self.settings), "read_only": read_only}
            )
        if self.key_plugin:
            shutil.copyfile(self.key_plugin, plugins / "key-model-access.so")
            scope = digest("cli-proxy-api:caller-scope:v1\0" + self.limited)
            pc["key-model-access"] = {
                "enabled": True,
                "priority": 10,
                "version": 2,
                "policies": [{"caller_scope": scope, "deny_models": ["doubao*"]}],
            }
        env = {
            "PATH": "/usr/local/go/bin:/usr/bin:/bin",
            "HOME": str(r),
            "TMPDIR": str(r),
            "XDG_CONFIG_HOME": str(r),
            "LANG": "C.UTF-8",
            "TZ": "Asia/Shanghai",
        }
        proxy = ""
        if self.fixture:
            proxy = "http://127.0.0.1:" + str(self.fixture.server_port)
            env.update(
                {
                    "SSL_CERT_FILE": str(self.root / "loopback.pem"),
                    "SSL_CERT_DIR": str(self.root / "empty-ca"),
                    "HTTPS_PROXY": proxy,
                    "HTTP_PROXY": proxy,
                }
            )
        cfg = {
            "config-version": 8,
            "server": {
                "host": HOST,
                "port": self.port,
                "discovery": {"enabled": False},
            },
            "management": {
                "allow-remote": False,
                "secret-key": self.admin,
                "disable-control-panel": True,
                "disable-auto-update-panel": True,
            },
            "access": {
                "api-keys": [self.user, self.limited]
                if self.key_plugin
                else [self.user]
            },
            "oauth": {"auth-dir": str(self.auths)},
            "routing": {
                "retry": {
                    "request-retry": 0,
                    "max-retry-credentials": 1,
                    "max-retry-interval": 0,
                }
            },
            "requests": {"proxy-url": proxy, "streaming": {"bootstrap-retries": 0}},
            "plugins": {"enabled": True, "dir": str(plugins), "configs": pc},
            "observability": {
                "logs": {
                    "logging-to-file": False,
                    "request-log": False,
                    "debug": False,
                },
                "usage": {"usage-statistics-enabled": True},
            },
        }
        conf = r / "config.yaml"
        conf.write_text(yaml.safe_dump(cfg))
        conf.chmod(0o600)
        process = subprocess.Popen(
            [str(self.exe), "--config", str(conf), "--local-model", "--no-browser"],
            cwd=r,
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.STDOUT,
        )
        self.process = process
        try:
            until = time.monotonic() + 20
            while time.monotonic() < until:
                if process.poll() is not None:
                    raise RuntimeError(
                        "host stopped at startup: " + str(process.returncode)
                    )
                try:
                    with socket.create_connection((HOST, self.port), timeout=0.3):
                        break
                except OSError:
                    threading.Event().wait(0.15)
            else:
                raise RuntimeError("startup timeout")
            # Only send the lab's own short-lived keys to our own socket.
            fds = {
                os.readlink(f)
                for f in (Path("/proc") / str(process.pid) / "fd").iterdir()
                if f.is_symlink()
            }
            matches = [
                line.split()
                for line in Path("/proc/net/tcp").read_text().splitlines()[1:]
                if line.split()[1] == "0100007F:%04X" % self.port
                and line.split()[3] == "0A"
            ]
            assert len(matches) == 1 and "socket:[" + matches[0][9] + "]" in fds, (
                "unexpected listener"
            )
            if self.fixture:
                until = time.monotonic() + 8
                while not self.models():
                    if time.monotonic() > until:
                        loaded = self.api("/v0/management/plugins")
                        files = self.api("/v0/management/auth-files")
                        emit(
                            "not ready",
                            plugins=len(loaded.get("plugins", [])),
                            provider=provider in str(loaded),
                            credentials=len(files.get("files", [])),
                            catalog_calls=self.fixture.catalogs,
                            unknown=self.fixture.unknown,
                        )
                        raise RuntimeError("catalog not ready")
                    threading.Event().wait(0.25)
            yield
        finally:
            if process.poll() is None:
                process.terminate()
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
                raise RuntimeError("host shutdown timeout")
            if process.returncode != 0:
                raise RuntimeError("host exit status " + str(process.returncode))


def check_protocols(lab, stub):
    msg = {"model": MODEL, "messages": [{"role": "user", "content": "SYNTHETIC"}]}
    for path, req, marker in [
        (CHAT, msg, b'"chat.completion"'),
        (RESPONSE, {"model": MODEL, "input": "SYNTHETIC"}, b'"response"'),
        (CLAUDE, {**msg, "max_tokens": 60}, b'"message"'),
    ]:
        for stream in (False, True):
            n = len(stub.histories)
            code, raw = lab.call(path, {**req, "stream": stream})
            emit(
                "protocol",
                path=path,
                stream=stream,
                status=code,
                single_attempt=len(stub.histories) - n,
            )
            assert code == 200 and len(stub.histories) == n + 1
            assert len(stub.deletes) == n + 1
            if stream:
                end = {
                    CHAT: b"data: [DONE]",
                    RESPONSE: b"response.completed",
                    CLAUDE: b"message_stop",
                }[path]
                assert end in raw and b"THETIC_OK" in raw, "missing terminal event"
            else:
                assert marker in raw and b"SYNTHETIC_OK" in raw, (
                    "invalid converted result"
                )
    tool = {
        "type": "function",
        "function": {
            "name": "read_number",
            "description": "test",
            "parameters": {
                "type": "object",
                "properties": {"n": {"type": "integer"}},
                "required": ["n"],
            },
        },
    }
    req = {
        **msg,
        "messages": [{"role": "user", "content": "USE_LOCAL_FIXTURE"}],
        "tools": [tool],
        "tool_choice": "required",
    }
    first = lab.api(CHAT, req)["choices"][0]["message"]
    call = first["tool_calls"][0]
    assert json.loads(call["function"]["arguments"]) == {"n": 17}
    second = lab.api(
        CHAT,
        {
            "model": MODEL,
            "tools": [tool],
            "messages": req["messages"]
            + [
                first,
                {"role": "tool", "tool_call_id": call["id"], "content": "ANSWER_17"},
            ],
        },
    )
    assert second["choices"][0]["message"]["content"] == "ROUNDTRIP_OK"
    code, raw = lab.call(CHAT, {**req, "stream": True})
    assert code == 200 and b"read_number" in raw and b"data: [DONE]" in raw
    assert stub.deletes == [
        {"cmd": 4171, "conversation_type": 3, "conversation_id_list": [str(38000000000000001 + i)]}
        for i in range(len(stub.histories))
    ]
    cleaned = len(stub.deletes)
    code, raw = lab.call(
        CHAT, {**req, "messages": [{"role": "user", "content": "BAD_ARGS"}]}
    )
    assert code >= 400 and b'"tool_calls":[' not in raw
    assert len(stub.deletes) == cleaned
    emit("tools", paired=True, stream=True, invalid_rejected=True)


def run(exe, library, key_plugin, old):
    with (
        tempfile.TemporaryDirectory(prefix="dw-cpa-fixture-") as tmp,
        fixture(Path(tmp)) as stub,
    ):
        root = Path(tmp)
        lab = Lab(root, exe, key_plugin, stub)
        a = sample()
        auth = lab.auths / (NEW + "-" + digest(NEW + "\0" + a["uid"])[:24] + ".json")
        auth.write_text(json.dumps(a))
        auth.chmod(0o600)
        with lab.start("before", OLD, old):
            before = lab.models()
            emit("OMC baseline", models=len(before), catalog_calls=stub.catalogs)
            assert (MODEL, NEW) in before and not lab.models(lab.limited)
        with lab.start("candidate", NEW, library):
            active = lab.models()
            emit(
                "native catalog",
                count=len(active),
                catalog_calls=stub.catalogs,
                unknown=stub.unknown,
            )
            assert active == [("doubao-auto", NEW), ("doubao-glm-5-4", NEW)]
            assert lab.call(PANEL, token="")[0] == 200
            assert lab.call(BASE + "snapshot", token="")[0] in [401, 403]
            assert lab.call(BASE + "settings", {"settings": {}}, token=lab.user)[0] in [
                401,
                403,
            ]
            assert lab.call("/v1/models", token="")[0] == 401 and not lab.models(
                lab.limited
            )
            n = len(stub.histories)
            assert (
                lab.call(
                    CHAT,
                    {
                        "model": MODEL,
                        "messages": [{"role": "user", "content": "SYNTHETIC"}],
                    },
                    lab.limited,
                )[0]
                == 403
            )
            assert n == len(stub.histories)
            snap = lab.api(BASE + "snapshot")
            assert (
                len(snap["accounts"]) == 1
                and "synthetic-device" not in str(snap)
                and "sessionid" not in str(snap)
            )
            ref = snap["accounts"][0]["id"]
            ids = {"ids": [ref]}
            assert lab.api(BASE + "usage", ids)[ref] == "ok"
            usage = lab.api(BASE + "snapshot")["accounts"][0]["usage"]
            assert usage["quota"]["summary"][0]["value"] == 2048
            assert usage["monthly"] == {"used": 2048, "total": 4096}
            assert lab.api(BASE + "import", {"records": [a]})["skipped"] == 1
            emit("auth and quota", management=True, restricted=True, duplicate=True)
            check_protocols(lab, stub)
            for _ in range(2):
                assert (
                    lab.api(BASE + "checkin", {**ids, "confirm": True})[ref]
                    == "checked"
                )
            assert stub.checkins == 1
            disabled = {**sample("fixture-2"), "disabled": True}
            assert lab.api(BASE + "import", {"records": [disabled]})["added"] == 1
            views = lab.api(BASE + "snapshot")["accounts"]
            assert len(views) == 2
            other = next(x for x in views if x["id"] != ref)
            assert (
                other["disabled"]
                and not other["models"]
                and not other["usage"].get("quota")
            )
            assert (
                lab.api(BASE + "import", {"records": [sample("fixture-2")]})["skipped"]
                == 1
            )
            assert (
                lab.api(BASE + "checkin", {"ids": [other["id"]], "confirm": True})[
                    other["id"]
                ]
                == "disabled"
            )
            assert stub.checkins == 1
            emit("secondary account", disabled=True, isolated=True)
            lab.api(
                BASE + "settings",
                {
                    "settings": {
                        "auto": False,
                        "hour": 9,
                        "hidden": ["doubao-glm-5-4"],
                        "order": [],
                    }
                },
            )
        with lab.start("reload", NEW, library):
            assert (
                lab.models() == [(MODEL, NEW)]
                and lab.api(BASE + "checkin", {**ids, "confirm": True})[ref]
                == "checked"
                and stub.checkins == 1
            )
            n = len(stub.histories)
            cleaned = len(stub.deletes)
            code, raw = lab.call(
                CHAT,
                {
                    "model": MODEL,
                    "messages": [{"role": "user", "content": "TRUNCATED"}],
                    "stream": True,
                },
            )
            emit(
                "disconnect",
                code=code,
                attempts=len(stub.histories) - n,
                false_done=b"data: [DONE]" in raw,
            )
            assert (
                len(stub.histories) == n + 1
                and len(stub.deletes) == cleaned
                and b"data: [DONE]" not in raw
                and b'"finish_reason":"stop"' not in raw
            )
        with lab.start("readonly", NEW, library, read_only=True):
            snap = lab.api(BASE + "snapshot")
            assert snap["read_only"] and not snap["settings"]["auto"]
            assert lab.call(BASE + "checkin", {**ids, "confirm": True})[0] == 403
            assert lab.call(BASE + "status", {**ids, "disabled": True})[0] == 403
            assert lab.api(BASE + "usage", ids)[ref] == "ok" and stub.checkins == 1
            emit("read-only mode", credentials=len(snap["accounts"]), writes=False)
        with lab.start("rollback", OLD, old):
            assert lab.models() == before and not lab.models(lab.limited)
        current = json.loads(auth.read_bytes())
        changed = set(current.keys()) | set(a.keys())
        emit(
            "rollback checks",
            differences=sorted(k for k in changed if current.get(k) != a.get(k)),
            unknown=stub.unknown,
            blocked=stub.blocked,
        )
        assert current == a and stub.unknown == 0 and not stub.blocked.get("doubao.com")
        emit(
            "PASS",
            old_restored=True,
            fixture_generations=len(stub.histories),
            fixture_checkins=stub.checkins,
            upstream=0,
        )


if __name__ == "__main__":
    run(*(Path(p).resolve(strict=True) for p in sys.argv[1:]))
