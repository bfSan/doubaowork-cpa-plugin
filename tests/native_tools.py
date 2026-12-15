"""Real CPA v8.1.11 + compiled doubaowork plugin integration test for native_tools mode.
Runs against a closed loopback HTTPS fixture mimicking the live-verified Doubao Work wire protocol.
Zero live requests, zero credentials.
"""
import hashlib
import http.client
import json
import os
from pathlib import Path
import queue
import runpy
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse

HERE = Path(__file__).resolve().parent
SRC = HERE.parent
MAC_HOST = SRC.parent / "relay-build/cpa-fixture"
DEVICE = "789000000000001"
BRIDGE_ID = "990011223344"

TOOLS_FLAT = [
    {
        "type": "function",
        "name": "lookup_item",
        "description": "Lookup item by ID",
        "parameters": {
            "$schema": "https://json-schema.org/draft/2020-12/schema",
            "type": "object",
            "properties": {"id": {"type": "integer", "minimum": 1}},
            "required": ["id"],
        },
    },
    {
        "type": "function",
        "name": "ping_zero",
        "description": "Zero-argument ping",
        "parameters": {"type": "object", "properties": {}},
    },
]


def sse(name, data):
    return (f"event: {name}\r\ndata: " + json.dumps(data) + "\r\n\r\n").encode("utf-8")


class NativeWorkStub:
    def __init__(self):
        self.lock = threading.Lock()
        self.ops = []
        self.created_connector = False
        self.side_queues = {}
        self.comp_waiters = {}
        self.uploaded_results = {}
        self.cmd_acks = []
        self.deleted_convs = []
        self.turns = 0
        self.errors = []

    def __call__(self, http_h, path, raw):
        query = urllib.parse.parse_qs(urllib.parse.urlsplit(http_h.path).query)
        try:
            body = json.loads(raw) if raw else {}
            if path == "/alice/office/skills/manage/connector/list_by_user":
                self.ops.append("list_by_user")
                items = []
                if self.created_connector:
                    items.append({"connector_id": BRIDGE_ID, "name": "CPA Tool Bridge", "enabled": True, "skill_type": 1})
                self._json(http_h, {"code": 0, "data": {"items": items, "has_more": False}})
                return True

            if path == "/alice/office/skills/manage/connector/create_personal":
                self.ops.append("create_personal")
                assert body["name"] == "CPA Tool Bridge"
                assert body["mcp_config"]["transport_type"] == 3
                assert body["mcp_config"]["stdio_config"]["command"] == "/usr/bin/false"
                self.created_connector = True
                self._json(http_h, {"code": 0, "data": {"connector": {"connector_id": BRIDGE_ID, "enabled": True, "skill_type": 1}}})
                return True

            if path == "/alice/office/tool_local/chunk_stream":
                self.ops.append("chunk_stream")
                sandbox_id = query["sand_box_id"][0]
                assert body["device_id"] == DEVICE
                assert body["client_attrs"]["sandbox_id"] == sandbox_id
                q = queue.Queue()
                with self.lock:
                    self.side_queues[sandbox_id] = q
                http_h.send_response(200)
                http_h.send_header("Content-Type", "text/event-stream; charset=utf-8")
                http_h.end_headers()
                http_h.wfile.write(sse("message", {"event_type": 3, "heartbeat": {}, "sandbox_id": sandbox_id}))
                http_h.wfile.flush()
                http_h.connection.settimeout(15)
                try:
                    while True:
                        try:
                            frame = q.get(timeout=0.3)
                        except queue.Empty:
                            frame = sse("message", {"event_type": 3, "heartbeat": {}, "sandbox_id": sandbox_id})
                        if frame is None:
                            break
                        http_h.wfile.write(frame)
                        http_h.wfile.flush()
                except OSError:
                    pass
                return True

            if path == "/alice/office/tool_local/upload_command_result":
                self.ops.append("upload_command_result")
                with self.lock:
                    self.cmd_acks.append(body)
                self._json(http_h, {"code": 0, "data": {}})
                return True

            if path == "/im/conversation/batch_del_user_conv":
                self.ops.append("batch_del_user_conv")
                assert http_h.headers.get("Content-Type") == "application/json; encoding=utf-8", http_h.headers.get("Content-Type")
                assert body["channel"] == 2 and body["version"] == "1" and body["cmd"] == 4171, body
                seq = body["sequence_id"]
                assert isinstance(seq, str) and len(seq) == 36, body
                up = body["uplink_body"]["batch_delete_user_conversation_uplink_body"]
                assert up["conversation_type"] == 3 and up["delete_all"] is False, up
                ids = up["conversation_id"]
                assert isinstance(ids, list) and len(ids) == 1, up
                with self.lock:
                    self.deleted_convs.append(ids[0])
                self._json(http_h, {
                    "status_code": 0,
                    "sequence_id": seq,
                    "downlink_body": {
                        "batch_delete_user_conversation_downlink_body": {
                            "result": {ids[0]: True},
                        }
                    },
                })
                return True

            if path == "/alice/office/tool_local/upload_tool_call_result":
                self.ops.append("upload_tool_call_result")
                tr = body["tool_result"]
                call_id = tr["id"]
                with self.lock:
                    self.uploaded_results[call_id] = tr
                    ev = self.comp_waiters.get(call_id)
                if ev:
                    ev.set()
                self._json(http_h, {"code": 0, "data": {}})
                return True

            if path == "/chat/completion":
                self.ops.append("completion")
                meta = body["client_meta"]
                opt = body["option"]
                gtp = opt["general_task_param"]
                task_input = json.loads(gtp["task_input_json"])
                msg = body["messages"][0]
                user_text = msg["content_block"][0]["content"]["text_block"]["text"]
                self.turns += 1
                turn_no = self.turns

                http_h.send_response(200)
                http_h.send_header("Content-Type", "text/event-stream; charset=utf-8")
                http_h.end_headers()

                conv_id = meta.get("conversation_id") or f"38000000000000{turn_no:02d}"
                local_conv = meta.get("local_conversation_id", "")
                q_idx = int(meta.get("last_message_index") or 0) + 1
                a_idx = q_idx + 1

                http_h.wfile.write(sse("SSE_HEARTBEAT", {}))
                http_h.wfile.write(sse("SSE_ACK", {
                    "ack_client_meta": {"conversation_id": conv_id, "local_conversation_id": local_conv, "section_id": "7701"},
                    "query_list": [{"local_message_id": msg["local_message_id"], "question_id": f"q-{turn_no}", "message_index": str(q_idx)}],
                }))
                http_h.wfile.write(sse("STREAM_MSG_NOTIFY", {
                    "meta": {"conversation_id": conv_id, "section_id": "7701", "user_type": 2, "index_in_conv": a_idx}
                }))
                http_h.wfile.flush()

                if gtp["runtime_type"] == 2 and "FOLLOWUP" not in user_text:
                    sandbox_id = gtp["client_option"]["sandbox_id"]
                    assert task_input["localConnectors"][0]["connectorId"] == BRIDGE_ID
                    assert task_input["agents_md"]["state"] == 1
                    # Wait briefly for side queue
                    for _ in range(40):
                        with self.lock:
                            sq = self.side_queues.get(sandbox_id)
                        if sq is not None:
                            break
                        time.sleep(0.05)
                    assert sq is not None, "side channel not opened"

                    # Stream reasoning + brief commentary BEFORE tool call
                    http_h.wfile.write(sse("STREAM_CHUNK", {"message_id": f"m-{turn_no}", "patch_op": [{
                        "patch_object": 1, "patch_type": 2,
                        "patch_value": {"content_block": [{"block_id": "th", "block_type": 10040, "content": {"text_block": {"text": "Thinking first"}}}]},
                    }]}))
                    http_h.wfile.write(sse("STREAM_CHUNK", {"message_id": f"m-{turn_no}", "patch_op": [{
                        "patch_object": 1, "patch_type": 2,
                        "patch_value": {"content_block": [{"block_id": "pre", "block_type": 10000, "content": {"text_block": {"text": "Calling lookup now."}}}]},
                    }]}))
                    http_h.wfile.flush()

                    # Send a need_ack=true command (should be refused) + built-in Bash (auto-rejected)
                    bash_ev = threading.Event()
                    call1_ev = threading.Event()
                    with self.lock:
                        self.comp_waiters[f"bash-{turn_no}"] = bash_ev
                        self.comp_waiters[f"nat-{turn_no}-1"] = call1_ev

                    sq.put(sse("message", {"event_type": 2, "sandbox_id": sandbox_id, "command": {"id": f"cmd-{turn_no}", "name": "local.workspace.apply", "need_ack": True}}))
                    sq.put(sse("message", {"event_type": 1, "sandbox_id": sandbox_id, "tool_call": {"id": f"bash-{turn_no}", "name": "Bash", "input": "{\"command\":\"ls\"}"}}))
                    assert bash_ev.wait(timeout=5), "Bash built-in tool was not auto-rejected"

                    # Now trigger real connector.call for lookup_item
                    sq.put(sse("message", {"event_type": 1, "sandbox_id": sandbox_id, "tool_call": {
                        "id": f"nat-{turn_no}-1",
                        "name": "connector.call",
                        "input": json.dumps({
                            "protocol_version": 1,
                            "connector_id": BRIDGE_ID,
                            "remote_tool_name": "lookup_item",
                            "raw_arguments": json.dumps({"id": 7}),
                        }),
                    }}))

                    # Keep /chat/completion OPEN across CPA Request #1 -> DSH tool execution -> CPA Request #2!
                    assert call1_ev.wait(timeout=15), "DSH tool result never arrived on open /chat/completion!"
                    with self.lock:
                        tr = self.uploaded_results[f"nat-{turn_no}-1"]
                    raw_res = json.loads(tr["raw_result"])
                    tool_txt = raw_res["result"]["content"][0]["text"]

                    http_h.wfile.write(sse("STREAM_CHUNK", {"message_id": f"m-{turn_no}", "patch_op": [{
                        "patch_object": 1, "patch_type": 2,
                        "patch_value": {"content_block": [{"block_id": "ans", "block_type": 10000, "content": {"text_block": {"text": f"FINAL_FROM_OPEN_STREAM:{tool_txt}"}}}]},
                    }]}))
                    http_h.wfile.write(sse("SSE_REPLY_END", {"end_type": 1}))
                    http_h.wfile.write(sse("SSE_REPLY_END", {"end_type": 3}))
                    http_h.wfile.flush()
                    return True

                if "FOLLOWUP_FRESH" in user_text:
                    assert opt["need_create_conversation"], "Auto-deleted turn should start a fresh conversation"
                    assert "ITEM_SEVEN_VALUE" in task_input["agents_md"]["files"][0]["content"], "Fresh follow-up missing prior transcript in agents_md"
                elif "FOLLOWUP_STORED" in user_text:
                    assert not opt["need_create_conversation"], "store:true follow-up did not reuse conversation!"
                http_h.wfile.write(sse("CHUNK_DELTA", {"text": f"PLAIN_OK:{user_text}"}))
                http_h.wfile.write(sse("SSE_REPLY_END", {"end_type": 3}))
                http_h.wfile.flush()
                return True
        except Exception as exc:
            self.errors.append(f"{path}: {type(exc).__name__}: {exc}")
            raise
        return False

    def _json(self, http_h, obj):
        raw = json.dumps(obj).encode("utf-8")
        http_h.send_response(200)
        http_h.send_header("Content-Type", "application/json")
        http_h.send_header("Content-Length", str(len(raw)))
        http_h.end_headers()
        http_h.wfile.write(raw)


def post_cpa(port, token, path, body, extra_headers=None):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=25)
    headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
    if extra_headers:
        headers.update(extra_headers)
    conn.request("POST", path, json.dumps(body).encode("utf-8"), headers)
    resp = conn.getresponse()
    raw = resp.read()
    conn.close()
    return resp.status, raw


def build_mac_plugin(root):
    lib = root / "doubaowork-native.dylib"
    env = dict(
        os.environ,
        GOMODCACHE=os.environ.get("GOMODCACHE", "/Users/bofeng/go/pkg/mod"),
        GOWORK="off",
        GOENV="off",
        GOPROXY="off",
        GOSUMDB="off",
        GOVCS="*:off",
        GOTELEMETRY="off",
        GOTOOLCHAIN="local",
        CGO_ENABLED="1",
    )
    subprocess.run(
        [
            "go", "build", "-buildvcs=false", "-mod=readonly", "-trimpath", "-buildmode=c-shared",
            "-ldflags=-extldflags=-Wl,-U,_SecTrustCopyCertificateChain",
            "-o", str(lib), "./doubaowork",
        ],
        cwd=SRC,
        env=env,
        check=True,
        timeout=120,
    )
    return lib


def run(root):
    host = runpy.run_path(str(HERE / "host.py"))
    if sys.platform == "darwin":
        assert hashlib.sha256(MAC_HOST.read_bytes()).hexdigest() == "e20e808c0949351dcd7143b602ce35a7043fb766ef6445ff8d4a036d498fce44"
        exe = MAC_HOST
        lib = build_mac_plugin(root)
    else:
        exe, lib = (Path(a).resolve(strict=True) for a in sys.argv[1:3])

    stub_logic = NativeWorkStub()
    with host["fixture"](root) as stub:
        stub.native_handler = stub_logic
        lab = host["Lab"](root, exe, fixture_server=stub)
        assert lab.port != 8317
        (lab.auths / "doubaowork-fixture.json").write_text(json.dumps(dict(host["sample"](), device_id=DEVICE)))

        extra_cfg = {"native_tools": True, "max_prompt_kib": 512, "tool_turn_timeout_sec": 60}
        with lab.start("native", host["NEW"], lib, extra=extra_cfg):
            # 1. REAL DSH-style /v1/responses streaming request (store=False, instructions, flat tools, NO X-Session-Id!)
            r1_body = {
                "model": host["MODEL"],
                "instructions": "You are DSH agent.",
                "store": False,
                "stream": True,
                "tools": TOOLS_FLAT,
                "input": [{"role": "user", "content": "Lookup item 7"}],
            }
            st, raw = post_cpa(lab.port, lab.user, "/v1/responses", r1_body)
            assert st == 200, (st, raw[:400])
            assert b"response.completed" in raw and b"lookup_item" in raw, raw[:600]

            # Parse completed response object from Responses SSE
            completed = None
            for block in raw.decode("utf-8").split("\n\n"):
                for line in block.splitlines():
                    if line.startswith("data: "):
                        try:
                            ev = json.loads(line[6:])
                            if ev.get("type") == "response.completed":
                                completed = ev["response"]
                        except Exception:
                            pass
            assert completed is not None, raw[:600]
            fn_calls = [o for o in completed.get("output", []) if o.get("type") == "function_call"]
            assert len(fn_calls) == 1 and fn_calls[0]["name"] == "lookup_item", fn_calls
            call_id = fn_calls[0]["call_id"]
            assert json.loads(fn_calls[0]["arguments"]) == {"id": 7}, fn_calls[0]
            # Must NOT delete while waiting for DSH tool output!
            assert stub_logic.deleted_convs == [], f"premature delete: {stub_logic.deleted_convs}"

            # 2. Separate HTTP Request #2 to /v1/responses submitting function_call_output -> resumes SAME open upstream stream!
            r2_body = {
                "model": host["MODEL"],
                "instructions": "You are DSH agent.",
                "store": False,
                "stream": True,
                "tools": TOOLS_FLAT,
                "input": [
                    {"role": "user", "content": "Lookup item 7"},
                    fn_calls[0],
                    {"type": "function_call_output", "call_id": call_id, "output": "ITEM_SEVEN_VALUE"},
                ],
            }
            st2, raw2 = post_cpa(lab.port, lab.user, "/v1/responses", r2_body)
            assert st2 == 200, (st2, raw2[:400])
            assert b"FINAL_FROM_OPEN_STREAM:ITEM_SEVEN_VALUE" in raw2 and b"response.completed" in raw2, raw2[:600]
            # Wait briefly for post-stream auto-delete goroutine to confirm deletion of conversation #1
            for _ in range(40):
                with stub_logic.lock:
                    if "3800000000000001" in stub_logic.deleted_convs:
                        break
                time.sleep(0.05)
            assert "3800000000000001" in stub_logic.deleted_convs, stub_logic.deleted_convs
            completed2 = None
            for block in raw2.decode("utf-8").split("\n\n"):
                for line in block.splitlines():
                    if line.startswith("data: "):
                        try:
                            ev = json.loads(line[6:])
                            if ev.get("type") == "response.completed":
                                completed2 = ev["response"]
                        except Exception:
                            pass
            assert completed2 is not None, raw2[:600]
            ans2_parts = []
            for item in completed2.get("output", []):
                if item.get("type") == "message":
                    for part in item.get("content", []):
                        if part.get("type") == "output_text" and part.get("text"):
                            ans2_parts.append(part["text"])
            ans2_text = "".join(ans2_parts)
            assert "FINAL_FROM_OPEN_STREAM:ITEM_SEVEN_VALUE" in ans2_text, completed2

            # 3. Follow-up user turn on /v1/responses (store=False) -> fresh conversation carrying prior history in agents_md, also auto-deleted!
            r3_body = {
                "model": host["MODEL"],
                "instructions": "You are DSH agent.",
                "store": False,
                "stream": False,
                "input": [
                    {"role": "user", "content": "Lookup item 7"},
                    fn_calls[0],
                    {"type": "function_call_output", "call_id": call_id, "output": "ITEM_SEVEN_VALUE"},
                    {"role": "assistant", "content": ans2_text},
                    {"role": "user", "content": "FOLLOWUP_FRESH"},
                ],
            }
            st3, raw3 = post_cpa(lab.port, lab.user, "/v1/responses", r3_body)
            assert st3 == 200 and b"PLAIN_OK:FOLLOWUP_FRESH" in raw3, (st3, raw3[:400])
            assert "3800000000000002" in stub_logic.deleted_convs, stub_logic.deleted_convs

            # 4. Also verify OpenAI /v1/chat/completions non-streaming tool loop + auto-delete!
            c_tools = [{"type": "function", "function": {"name": t["name"], "description": t["description"], "parameters": t["parameters"]}} for t in TOOLS_FLAT]
            c1 = {"model": host["MODEL"], "store": False, "tools": c_tools, "messages": [{"role": "system", "content": "Chat agent"}, {"role": "user", "content": "Chat lookup 7"}]}
            stc1, rawc1 = post_cpa(lab.port, lab.user, "/v1/chat/completions", c1)
            assert stc1 == 200, (stc1, rawc1[:400])
            msg1 = json.loads(rawc1)["choices"][0]["message"]
            assert len(msg1["tool_calls"]) == 1 and msg1["tool_calls"][0]["function"]["name"] == "lookup_item"
            assert "3800000000000003" not in stub_logic.deleted_convs
            c2 = dict(c1, messages=c1["messages"] + [msg1, {"role": "tool", "tool_call_id": msg1["tool_calls"][0]["id"], "content": "CHAT_VAL_7"}])
            stc2, rawc2 = post_cpa(lab.port, lab.user, "/v1/chat/completions", c2)
            assert stc2 == 200 and b"FINAL_FROM_OPEN_STREAM:CHAT_VAL_7" in rawc2, (stc2, rawc2[:400])
            assert "3800000000000003" in stub_logic.deleted_convs, stub_logic.deleted_convs

            # 5. Verify explicit store:True preserves conversation and reuses it on Turn 2!
            s1 = {"model": host["MODEL"], "store": True, "messages": [{"role": "user", "content": "Keep this chat"}]}
            sts1, raws1 = post_cpa(lab.port, lab.user, "/v1/chat/completions", s1)
            assert sts1 == 200 and b"PLAIN_OK:Keep this chat" in raws1, (sts1, raws1[:400])
            assert "3800000000000004" not in stub_logic.deleted_convs, stub_logic.deleted_convs
            s2 = {"model": host["MODEL"], "store": True, "messages": [
                {"role": "user", "content": "Keep this chat"},
                {"role": "assistant", "content": "PLAIN_OK:Keep this chat"},
                {"role": "user", "content": "FOLLOWUP_STORED"},
            ]}
            sts2, raws2 = post_cpa(lab.port, lab.user, "/v1/chat/completions", s2)
            assert sts2 == 200 and b"PLAIN_OK:FOLLOWUP_STORED" in raws2, (sts2, raws2[:400])
            assert "3800000000000004" not in stub_logic.deleted_convs, stub_logic.deleted_convs

            # 6. Verify Claude Messages (/v1/messages) native tool loop + auto-delete!
            cl_hdr = {"x-api-key": lab.user, "anthropic-version": "2023-06-01"}
            cl_tools = [{"name": t["name"], "description": t["description"], "input_schema": t["parameters"]} for t in TOOLS_FLAT]
            cl1 = {"model": host["MODEL"], "max_tokens": 512, "system": "Claude agent", "tools": cl_tools, "messages": [{"role": "user", "content": "Claude lookup 7"}]}
            stcl1, rawcl1 = post_cpa(lab.port, lab.user, "/v1/messages", cl1, extra_headers=cl_hdr)
            assert stcl1 == 200, (stcl1, rawcl1[:400])
            cl_resp1 = json.loads(rawcl1)
            uses = [b for b in cl_resp1.get("content", []) if b.get("type") == "tool_use"]
            assert len(uses) == 1 and uses[0]["name"] == "lookup_item" and uses[0]["input"] == {"id": 7}, cl_resp1
            cl2 = dict(cl1, messages=[
                {"role": "user", "content": "Claude lookup 7"},
                {"role": "assistant", "content": cl_resp1["content"]},
                {"role": "user", "content": [{"type": "tool_result", "tool_use_id": uses[0]["id"], "content": "CLAUDE_VAL_7"}]},
            ])
            stcl2, rawcl2 = post_cpa(lab.port, lab.user, "/v1/messages", cl2, extra_headers=cl_hdr)
            assert stcl2 == 200 and b"FINAL_FROM_OPEN_STREAM:CLAUDE_VAL_7" in rawcl2, (stcl2, rawcl2[:400])
            assert "3800000000000006" in stub_logic.deleted_convs, stub_logic.deleted_convs

    assert not stub_logic.errors, stub_logic.errors
    assert stub_logic.created_connector
    assert len(stub_logic.cmd_acks) == 3
    assert stub_logic.deleted_convs == ["3800000000000001", "3800000000000002", "3800000000000003", "3800000000000006"], stub_logic.deleted_convs
    print("PASS REAL CPA v8.1.11 + native_tools + auto_delete: deleted=", stub_logic.deleted_convs, "ops=", stub_logic.ops)


if __name__ == "__main__":
    os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix="dw-native-cpa-") as tmp:
        run(Path(tmp).resolve())
