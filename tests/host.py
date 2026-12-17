"""CPA v8 integration tests. Only synthetic credentials. All outgoing requests
terminate on a local fixture; no upstream, machine-wide CA or plugin test flags.
Smoke: python3 tests/host.py /path/to/cli-proxy-api /path/to/doubaowork.so
For the upgrade suite append /path/to/key-model-access.so /path/to/omc-doubaowork-oauth.so
"""

import contextlib
import hashlib
import http.client
import http.server
import json
import os
import pathlib
import runpy
import secrets
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
import uuid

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
RELAY = runpy.run_path(str(Path(__file__).resolve().parents[1] / "scripts/relay_config.py"))
API_MODEL = RELAY["ALIAS"]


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
    """Closed local HTTPS fixture for two known hosts. Never forwards traffic."""

    def log_message(self, *args):
        pass

    def do_CONNECT(self):
        if self.path not in ("www.doubao.com:443", "ark.cn-beijing.volces.com:443") or self.client_address[0] != HOST:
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
            handler = ArkStub if self.path.startswith("ark.") else Stub
            handler(stream, self.client_address, self.server)
        self.close_connection = True


class ArkStub(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        assert self.path == "/api/v3/chat/completions"
        assert self.headers.get("Authorization") == "Bearer " + self.server.ark_key
        assert not self.headers.get("Cookie") and not self.headers.get("x-api-key")
        size = int(self.headers["Content-Length"])
        assert 0 < size <= 500000
        raw = self.rfile.read(size)
        req = json.loads(raw)
        assert req["model"] == "ep-synthetic" and b"local_permissions" not in raw
        assert not any(k.encode() in raw for k in self.server.client_keys)
        self.server.ark_posts += 1
        msgs = req["messages"]
        last = msgs[-1]
        if last["content"] in ("FAIL_401", "FAIL_429"):
            self.send_response(int(last["content"][-3:]))
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"error":{"message":"synthetic rejection"}}')
            return
        answer = {"role": "assistant", "content": "SYNTHETIC_OK"}
        finish = "stop"
        if last["role"] == "tool":
            called, = msgs[-2]["tool_calls"]
            assert called["id"] == last["tool_call_id"] and called["id"] in self.server.issued
            assert last["content"] == "ANSWER_17" and msgs[-3]["content"] == "READ_NUMBER"
            assert json.loads(called["function"]["arguments"]) == {"n": 17}
            answer["content"] = "RESUMED_OK"
        elif last["content"] == "  literal {x}\n第二行 ":
            assert msgs == [dict(role="system", content="KEEP_CONTEXT"),
                            dict(role="user", content="earlier"),
                            dict(role="assistant", content="previous reply"), last]
            assert not any(k in req for k in ("conversation_id", "session_id", "previous_response_id"))
        elif last["content"] == "READ_NUMBER":
            tools = req["tools"]
            assert tools[-1]["function"]["name"] == "read_number"
            assert tools[-1]["function"]["parameters"]["required"] == ["n"]
            if len(tools) == 132:
                assert msgs[0] == {"role":"system", "content":"KEEP_CONTEXT"}
                assert req["tool_choice"] == "required" and req["parallel_tool_calls"] is False
            else:
                assert len(tools) == 2
            cid = "call_fixture_%d" % self.server.ark_posts
            self.server.issued.add(cid)
            call = dict(type="function", id=cid, function=dict(name="read_number", arguments='{"n":17}'))
            if req.get("stream"):
                call["index"] = 0
            answer = dict(role="assistant", tool_calls=[call])
            finish = "tool_calls"
        else:
            assert last["content"] in ("SYNTHETIC", "SYNTHETIC_LOW", "USE_LOCAL_FIXTURE")
            if last["content"] == "USE_LOCAL_FIXTURE":
                assert req["tool_choice"] == "none"
        stream = req.get("stream", False)
        meta = dict(id="chatcmpl-test", created=1700000000, model=req["model"],
                    object="chat.completion.chunk" if stream else "chat.completion")
        usage = dict(prompt_tokens=17, completion_tokens=4, total_tokens=21)
        if stream:
            frames = [dict(meta, choices=[dict(index=0, delta=answer, finish_reason=None)]),
                      dict(meta, choices=[dict(index=0, delta={}, finish_reason=finish)], usage=usage)]
            body = ("".join("data: " + json.dumps(f) + "\n\n" for f in frames) + "data: [DONE]\n\n").encode()
        else:
            body = json.dumps(dict(meta, choices=[dict(index=0, message=answer, finish_reason=finish)], usage=usage)).encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream" if stream else "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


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
        if getattr(self.server, "native_handler", None) is not None and not path.endswith("/brief_list"):
            if self.server.native_handler(self, path, raw):
                return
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
        elif path.endswith("/campaign/quota/records/"):
            assert json.loads(raw) == {"page_size": 20, "source_platforms": ["pc"]}
            data = {"records": [], "has_more": False}
        elif path.endswith("/landing/get"):
            assert json.loads(raw) == {}
            self.server.probes += 1
            data = dict(chosen_type=3, landing_cards=[dict(card_style=1, title="Daily", card_code="current", card_id="1", campaign_group_code="season_7", buttons=[dict(button_id="tap", content="Check in", interaction_type=2)])])
        elif path.endswith("/landing/checkin"):
            assert self.server.probes >= 2 and json.loads(raw) == {"scene":"season_7"}
            self.server.checkins += 1
            data = {"checked_in": True}
        elif path == "/chat/completion":
            typ = "text/event-stream"
            request = json.loads(raw)
            opt = request["option"]
            meta = request["client_meta"]
            assert (
                opt["agent_mode"] == 1 and opt["model_config"]["model_item_key"] == "9"
            )
            self.server.efforts.append((opt["model_config"]["reasoning_effort"], opt["aggregate_params"]["reasoning_effort"]))
            msg, = request["messages"]
            def literal(item):
                block, = item["content_block"]
                assert block["block_type"] == 10000
                return block["content"]["text_block"]["text"]
            text = literal(msg)
            query = msg["local_message_id"]
            assert uuid.UUID(query).version == 4 and query not in self.server.histories
            self.server.histories.add(query)
            history = opt.get("history_messages", [])
            assert not meta.get("local_permissions") and not opt.get("connector_info_list")
            assert "ext" not in opt and "localConnectors" not in raw.decode()
            assert "session_id" not in request and "synthetic-session" not in raw.decode()
            if text == "IN_FLIGHT":
                assert not history and opt["need_create_conversation"] is True
                self.server.in_flight.set()
                self.server.interrupted.wait(10)
                return
            assert text in ("FIRST", "NEXT", "LAST", "TRUNCATED")
            assert not history and not request.get("tools") and "tool_choice" not in request
            ack = {"ack_client_meta": {}, "query_list": [{"local_message_id": query, "question_id": "q" + query}]}
            i = ("FIRST", "NEXT", "LAST").index(text) if text != "TRUNCATED" else 0
            if text != "TRUNCATED":
                assert self.server.native == i
                self.server.native += 1
            assert opt["message_storage_type"] == 0 and opt["need_create_conversation"] == (i == 0)
            assert opt["conversation_init_option"]["need_ack_conversation"] is True
            cid = "38000000000000001" if text != "TRUNCATED" else "38000000000000002"
            assert meta["last_message_index"] == 2*i
            assert meta["conversation_id"] == (cid if i else "") and meta["last_section_id"] == ("77" if i else "")
            ack["ack_client_meta"] = {"conversation_id": cid, "section_id": "77"}
            if i == 0:
                assert meta["local_conversation_id"].startswith("local_")
                assert opt["conversation_mode"] == 2 and opt["conversation_init_ext"]["mode_id"] == "3"
                assert json.loads(opt["conversation_init_ext"]["agent_task_param"]) == {"runtime_type": 1}
                ack["ack_client_meta"]["local_conversation_id"] = meta["local_conversation_id"]
            ack["query_list"][0]["message_index"] = 2*i+1
            position = dict(meta=dict(conversation_id=cid, section_id="77", user_type=2, index_in_conv=str(2*i+2)))
            if not opt["need_create_conversation"]:
                assert "local_conversation_id" not in meta and "conversation_init_ext" not in opt
                assert "conversation_mode" not in opt and opt["aggregate_params"]["conversation_mode"] == ""
                assert "sub_conv_firstmet_type" not in request["ext"]
            task = {"runtime_type": 1, "agent_task_param": {"runtime_type": 1}}
            assert opt["general_task_param"] == task
            assert json.loads(request["ext"]["general_task_param"]) == task
            parts = ["SYN", "THETIC_OK"]
            msg_end = {"end_type": 1, "msg_finish_attr": {"brief": "partial"}}
            answer_end = {"end_type": 2, "answer_finish_attr": {"has_suggest": False}}
            reply_end = {"end_type": 3}
            # Synthetic order permutations; never turn a missing ReplyFinish into success.
            ends = [msg_end, answer_end] if text == "TRUNCATED" else (
                [msg_end, answer_end, reply_end, reply_end],
                [msg_end, reply_end, answer_end],
                [msg_end, answer_end, reply_end],
            )[i % 3]
            body = "event: SSE_ACK\r\ndata: " + json.dumps(ack) + "\r\n\r\n"
            if position:
                body += "event: STREAM_MSG_NOTIFY\r\ndata: " + json.dumps(position) + "\r\n\r\n"
            body += "".join(
                "event: CHUNK_DELTA\r\ndata: " + json.dumps({"text": x}) + "\r\n\r\n"
                for x in parts
            )
            for end in ends:
                body += "event: SSE_REPLY_END\r\ndata: " + json.dumps(end) + "\r\n\r\n"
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
            "subjectAltName=DNS:www.doubao.com,DNS:ark.cn-beijing.volces.com",
        ],
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    with http.server.ThreadingHTTPServer((HOST, 0), Fixture) as stub:
        stub.tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        stub.tls.load_cert_chain(cert, key)
        stub.histories = set()
        stub.efforts = []
        stub.ark_key = secrets.token_hex(24)
        stub.ark_posts = 0
        stub.issued = set()
        stub.native = 0
        stub.in_flight = threading.Event()
        stub.interrupted = threading.Event()
        stub.blocked = {}
        stub.unknown = stub.catalogs = stub.checkins = stub.probes = 0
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

    def call(self, path, body=None, token=None, timeout=20, session=None):
        headers = {"Accept-Encoding": "identity", "Content-Type": "application/json"}
        if token is None:
            token = self.admin if path.startswith("/v0/management/") else self.user
        if token:
            headers["Authorization"] = "Bearer " + token
        if session:
            headers["X-Session-Id"] = session
        if path == CLAUDE:
            headers["anthropic-version"] = "2023-06-01"
            if token:
                del headers["Authorization"]
                headers["x-api-key"] = token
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
    def start(self, tag, provider, library, read_only=False, extra=None):
        r = self.root / tag
        if library is None:
            RELAY["create"](r, 2, model="ep-synthetic", key=self.fixture.ark_key)
        elif not self.key_plugin:
            RELAY["create"](r, 2)
            self.admin = (r / "admin.key").read_text().strip()
            for f in self.auths.glob("*.json"):
                shutil.copyfile(f, r / "auths" / f.name)
        else:
            r.mkdir(mode=0o700)
        plugins = r / "plugins"
        plugins.mkdir(mode=0o700, exist_ok=True)
        extension = ".dylib" if sys.platform == "darwin" else ".so"
        if library is not None:
            shutil.copyfile(library, plugins / (provider + extension))
        pc = {provider: {"enabled": True, "max_concurrency": 1}}
        if provider == NEW:
            pc[provider].update(
                {"state_dir": str(self.settings), "read_only": read_only}
            )
            if extra:
                pc[provider].update(extra)
        if self.key_plugin:
            shutil.copyfile(self.key_plugin, plugins / ("key-model-access" + extension))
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
            if sys.platform == "darwin":
                env["GODEBUG"] = "x509usefallbackroots=1"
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
        if not self.key_plugin:
            cfg = json.loads(conf.read_text())
            cfg["server"]["port"] = self.port
            cfg["requests"]["proxy-url"] = proxy
            if extra and provider in cfg.get("plugins", {}).get("configs", {}):
                cfg["plugins"]["configs"][provider].update(extra)
            self.user, self.second = cfg["access"]["api-keys"]
            self.fixture.client_keys = [self.user, self.second]
            for n, k in enumerate(self.fixture.client_keys, 1):
                f = r / f"client-{n}.key"
                assert f.read_text().strip() == k and (f.stat().st_mode & 0o777) == 0o600
            assert self.user != self.second and (conf.stat().st_mode & 0o777) == 0o600
        conf.write_text(json.dumps(cfg, indent=2))
        conf.chmod(0o600)
        self.launch = (r, conf, env, provider)
        with self.restart():
            yield

    @contextlib.contextmanager
    def restart(self):
        # Keep the exact same synthetic callers, auth directory and state_dir.
        r, conf, env, provider = self.launch
        assert self.port != 8317 and HOST == "127.0.0.1" and r.parent == self.root
        self.expected_exit = 0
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
            if sys.platform == "darwin":
                listing = subprocess.check_output([
                    "/usr/sbin/lsof", "-nP", "-a", "-p", str(process.pid), "-iTCP", "-sTCP:LISTEN", "-Fn"
                ], text=True)
                assert [s for s in listing.splitlines() if s.startswith("n")] == [f"n{HOST}:{self.port}"]
            else:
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
                assert len(matches) == 1 and "socket:[" + matches[0][9] + "]" in fds, "unexpected listener"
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
            if process.returncode != self.expected_exit:
                raise RuntimeError("host exit status " + str(process.returncode))


def check_protocols(lab, stub):
    work_posts = len(stub.histories)
    msg = {"model": API_MODEL, "messages": [{"role": "user", "content": "SYNTHETIC"}]}
    for path, req, marker in [
        (
            CHAT,
            {**msg, "messages": [{"role": "user", "content": "SYNTHETIC_LOW"}], "reasoning_effort": "low"},
            b'"chat.completion"',
        ),
        (
            RESPONSE,
            {"model": API_MODEL, "input": "SYNTHETIC_LOW", "reasoning": {"effort": "low"}},
            b'"response"',
        ),
        (CLAUDE, {**msg, "max_tokens": 60}, b'"message"'),
    ]:
        for stream in (False, True):
            n = stub.ark_posts
            code, raw = lab.call(path, {**req, "stream": stream})
            emit(
                "protocol",
                path=path,
                stream=stream,
                status=code,
                single_attempt=stub.ark_posts - n,
            )
            assert code == 200 and stub.ark_posts == n + 1
            assert not stub.unknown and len(stub.histories) == work_posts
            assert stub.ark_key.encode() not in raw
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
    before = stub.ark_posts
    code, raw = lab.call(CHAT, dict(req, tool_choice="none"))
    assert code == 200 and b"SYNTHETIC_OK" in raw and stub.ark_posts == before+1
    assert not stub.unknown and len(stub.histories) == work_posts
    emit("tools", explicit_none=True)


def check_conversations(lab, stub):
    before = len(stub.histories)
    history = []
    for i, text in enumerate(("FIRST", "NEXT", "LAST")):
        history.append(dict(role="user", content=text))
        req = dict(model=MODEL, messages=history, stream=(i == 1))
        if i == 0:
            req["store"] = True
        if i == 1 and not lab.key_plugin:
            assert lab.call(CHAT, dict(req,stream=False), lab.second, session="synthetic-session")[0] == 409
        code, raw = lab.call(CHAT, req, session="synthetic-session")
        assert code == 200 and stub.native == i+1
        if i == 1:
            assert b"data: [DONE]" in raw and b"THETIC_OK" in raw
        else:
            assert json.loads(raw)["choices"][0]["message"]["content"] == "SYNTHETIC_OK"
        history.append(dict(role="assistant",content="SYNTHETIC_OK"))
    fork = [history[0], dict(role="assistant",content="EDITED"), dict(role="user",content="FORK")]
    code, raw = lab.call(CHAT, dict(model=MODEL,messages=fork), session="synthetic-session")
    assert code == 409 and stub.native == 3
    assert lab.call(CHAT,dict(model=MODEL,messages=fork,response_format={"type":"json_schema"}))[0] == 400
    assert not stub.unknown and len(stub.histories)==before+3
    emit("native conversation", created=1, continued=2, fork_rejected=True, unsupported_schema_rejected=True)


def check_direct(lab, stub):
    before = stub.ark_posts
    fn = dict(name='read_number', parameters={'type':'object','properties':{'n':{'type':'integer'}},'required':['n']})
    other = dict(name='read_other', parameters={'type':'object','properties':{}})
    tool = dict(type='function', function=dict(fn, strict=True))
    user = dict(role='user', content='READ_NUMBER')
    system = dict(role='system', content='KEEP_CONTEXT')
    tools = [dict(type='function', function=dict(other, name='aux_%d'%i)) for i in range(131)] + [tool]
    req = dict(model=API_MODEL, tools=tools, messages=[system,user], tool_choice='required', parallel_tool_calls=False)
    assert lab.call(CHAT,req,lab.limited)[0] == (403 if lab.key_plugin else 401)
    assert before == stub.ark_posts
    first = lab.api(CHAT,req)['choices'][0]
    call, = first['message']['tool_calls']
    assert call['id'].startswith('call_fixture_') and first['finish_reason']=='tool_calls'
    assert call['function']['name']=='read_number' and json.loads(call['function']['arguments'])=={'n':17}
    result = dict(role='tool',tool_call_id=call['id'],content='ANSWER_17')
    turns = [system,user,first['message'],result]
    assert lab.api(CHAT,dict(req,messages=turns,tool_choice='auto'))['choices'][0]['message']['content']=='RESUMED_OK'
    code,raw = lab.call(CHAT,dict(req,stream=True))
    assert code==200 and b'"tool_calls"' in raw and b'read_number' in raw and b'data: [DONE]' in raw
    req = dict(model=API_MODEL,tools=[dict(type='function',**item) for item in (other,fn)],input=[user])
    b, = [x for x in lab.api(RESPONSE,req)['output'] if x['type']=='function_call']
    assert b['call_id'].startswith('call_fixture_')
    answer = dict(type='function_call_output',call_id=b['call_id'],output='ANSWER_17')
    code,raw = lab.call(RESPONSE,dict(req,input=[user,b,answer],stream=True))
    assert code==200 and b'response.completed' in raw and b'RESUMED_OK' in raw
    req = dict(model=API_MODEL,tools=[dict(name=item['name'],input_schema=item['parameters']) for item in (other,fn)],messages=[user],max_tokens=128)
    c, = [x for x in lab.api(CLAUDE,req)['content'] if x['type']=='tool_use']
    assert c['id'].startswith('call_fixture_')
    answer = dict(type='tool_result',tool_use_id=c['id'],content='ANSWER_17')
    turns = [user,dict(role='assistant',content=[c]),dict(role='user',content=[answer])]
    code,raw = lab.call(CLAUDE,dict(req,messages=turns,stream=True))
    assert code==200 and b'message_stop' in raw and b'RESUMED_OK' in raw
    assert stub.ark_posts==before+7 and not stub.unknown
    emit('direct',upstream='loopback',pairs=3,dynamic_tools=132,real_tool_support='unverified')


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
            assert usage["activity"]["status"] == "available" and not stub.checkins
            assert lab.api(BASE + "import", {"records": [a]})["skipped"] == 1
            emit("auth and quota", management=True, restricted=True, duplicate=True)
            check_rejections(lab, stub)
            check_conversations(lab, stub)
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
            code, raw = lab.call(
                CHAT,
                {
                    "model": MODEL,
                    "messages": [{"role": "user", "content": "TRUNCATED"}],
                    "stream": True, "store": True,
                }, session="disconnect",
            )
            emit(
                "disconnect",
                code=code,
                attempts=len(stub.histories) - n,
                false_done=b"data: [DONE]" in raw,
            )
            assert (
                len(stub.histories) == n + 1
                and not stub.unknown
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


def check_rejections(lab, stub):
    start = len(stub.histories)
    for action in ('native', 'preview', 'discover', 'connector'):
        assert lab.call(BASE + action, {})[0] == 404
    u = dict(role="user",content="NEVER_SEND")
    chat = dict(model=MODEL, messages=[u])
    for path, req in [
        (CHAT, chat), (CHAT, dict(chat,store=False)),
        (CHAT, dict(chat,store=True,messages=[dict(role="system",content="x"),u])),
        (CHAT, dict(chat,store=True,tools=[dict(type="function",function=dict(name="color"))])),
        (CLAUDE, dict(chat,system="rule",max_tokens=64)),
        (RESPONSE,dict(model=MODEL,input="NEVER_SEND",instructions="rule",store=True)),
    ]:
        for stream in (False,True):
            code,raw=lab.call(path,dict(req,stream=stream),session="synthetic-session")
            assert code == 400 and b"NEVER_SEND" not in raw, (path,code,stream)
    assert lab.call(CHAT,dict(chat,store=True))[0] == 400
    assert len(stub.histories) == start and not stub.unknown
    emit("rejected before generation", count=13)


def check_restart(lab, stub, library):
    before = len(stub.histories)
    stub.native = 0
    session = "synthetic-session"
    first = dict(model=MODEL, messages=[dict(role="user", content="FIRST")], store=True)
    with lab.start("resume", NEW, library):
        assert lab.call(CHAT, first, session=session)[0] == 200 and stub.native == 1
    history = first["messages"].copy()
    for i, text in enumerate(("NEXT", "LAST"), 1):
        with lab.restart():
            history.extend([dict(role="assistant", content="SYNTHETIC_OK"), dict(role="user", content=text)])
            req = dict(model=MODEL, messages=history, stream=i == 1)
            assert lab.call(CHAT, first, session=session)[0] == 409
            assert lab.call(CHAT, req, lab.second, session=session)[0] == 409
            assert lab.call(CHAT, req, session="foreign")[0] == 409
            changed = [*history[:-2], dict(role="assistant", content="EDITED"), history[-1]]
            assert lab.call(CHAT, dict(req, messages=changed), session=session)[0] == 409
            code, raw = lab.call(CHAT, req, session=session)
            assert code == 200 and stub.native == i + 1
            if i == 1:
                assert b"[DONE]" in raw and b"THETIC_OK" in raw
            else:
                assert b"SYNTHETIC_OK" in raw
            if i == 2:
                pending = dict(model=MODEL, messages=[dict(role="user", content="IN_FLIGHT")], store=True)
                with contextlib.closing(http.client.HTTPConnection(HOST, lab.port, timeout=10)) as conn:
                    conn.request("POST", CHAT, json.dumps(pending), {"Authorization": "Bearer "+lab.user,
                                 "Content-Type": "application/json", "X-Session-Id": "interrupted"})
                    assert stub.in_flight.wait(5) and lab.process.poll() is None
                    lab.expected_exit = -signal.SIGKILL
                    lab.process.kill()
                    lab.process.wait(timeout=5)
                    stub.interrupted.set()
    with lab.restart():
        assert lab.call(CHAT, pending, session="interrupted")[0] == 409
        assert len(stub.histories) == before+4 and stub.native == 3
        assert not stub.unknown and not stub.checkins and not stub.ark_posts
    emit("restart", created=1, continued=2, crash_replay_blocked=True, rejected_forks=8)


def smoke(exe, library):
    with tempfile.TemporaryDirectory(prefix="dw-relay-") as tmp, fixture(Path(tmp)) as stub:
        root = Path(tmp)
        assert root.resolve().parent == Path(tempfile.gettempdir()).resolve() and root.name.startswith("dw-relay-")
        lab = Lab(root, exe, fixture_server=stub)
        auth = lab.auths / (NEW + "-fixture.json")
        auth.write_text(json.dumps(sample()))
        auth.chmod(0o600)

        def example(tag, *args, text=""):
            script = Path(__file__).resolve().parents[1] / "scripts/client.py"
            result = subprocess.run([sys.executable, "-I", script, root / tag / "client-2.key",
                                     "--port", str(lab.port), *args], input=text.encode(),
                                    capture_output=True, timeout=20, check=True)
            assert lab.second.encode() not in result.stdout + result.stderr
            return result.stdout

        with lab.start("candidate",NEW,library):
            assert (MODEL, NEW) in lab.models() and lab.call("/v1/models",token="")[0]==401
            assert lab.call(BASE+"snapshot", token=lab.user)[0] in (401,403)
            assert lab.call(PANEL, token="")[0] == 200
            snapshot = lab.api(BASE+"snapshot")
            assert len(snapshot["accounts"]) == 1 and "sessionid" not in str(snapshot)
            assert (root / "candidate/config.yaml").stat().st_mode & 0o777 == 0o600
            assert b"doubao-auto doubaowork" in example("candidate") and not stub.histories
            check_rejections(lab,stub)
            check_conversations(lab,stub)
            code, raw=lab.call(CHAT,dict(model=MODEL,messages=[dict(role="user",content="TRUNCATED")],store=True,stream=True),session="cut")
            assert b"[DONE]" not in raw and b'"finish_reason":"stop"' not in raw and len(stub.histories)==4
            assert stub.ark_posts == 0 and not stub.checkins and not stub.unknown
            emit("Work", accounts=1,clients=2,partial_success=False,posts=len(stub.histories))
        with lab.restart():
            assert lab.call(CHAT,dict(model=MODEL,messages=[dict(role="user",content="TRUNCATED")],store=True),session="cut")[0] == 409
            assert len(stub.histories) == 4
        check_restart(lab, stub, library)
        stub.native = 0
        with lab.start("example",NEW,library):
            output = example("example", "--create-work-chat", MODEL, text="FIRST\nNEXT\nLAST\n\n")
            assert output.count(b"SYNTHETIC_OK") == 3 and stub.native == 3 and not stub.ark_posts
            emit("example client", turns=3, upstream="loopback")
        with lab.start("ark", "ark-doubao", None):
            assert [m[0] for m in lab.models()] == [API_MODEL]
            assert lab.call("/v1/models",token="")[0] == 401
            assert lab.models(lab.second) == lab.models()
            assert b"SYNTHETIC_OK" in example("ark", "--ark-chat", text="SYNTHETIC\n\n")
            check_protocols(lab,stub)
            check_direct(lab,stub)
            turns = [dict(role="system", content="KEEP_CONTEXT"),
                     dict(role="user", content="earlier"),
                     dict(role="assistant", content="previous reply"),
                     dict(role="user", content="  literal {x}\n第二行 ")]
            response = lab.api(CHAT,dict(model=API_MODEL,messages=turns),lab.second)
            assert response["choices"][0]["message"]["content"] == "SYNTHETIC_OK"
        assert not stub.unknown and not stub.checkins and len(stub.histories)==11 and stub.ark_posts==16
        for status in (401,429):
            with lab.start("rejected-%d" % status, "ark-doubao", None):
                before = stub.ark_posts
                code, raw = lab.call(CHAT, dict(model=API_MODEL, messages=[dict(role="user",content=f"FAIL_{status}")]))
                assert code == status and stub.ark_posts == before+1 and stub.ark_key.encode() not in raw, (status,code)
                emit("upstream rejected", status=status, attempts=stub.ark_posts-before)
        assert not list(root.rglob("error-*.log"))
        emit("PASS", upstream=0,work_posts=len(stub.histories),ark_posts=stub.ark_posts,real_credentials=0)


if __name__ == "__main__":
    if not __debug__:
        sys.exit("Assertions required")
    (smoke if len(sys.argv)==3 else run)(*(Path(p).resolve(strict=True) for p in sys.argv[1:]))
