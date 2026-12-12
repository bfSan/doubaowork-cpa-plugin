// Dependency-free smoke test. Run the actual inline script against a tiny DOM
// with a same-origin fake management transport. No network or browser profile.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";
const html = readFileSync(new URL("../doubaowork/assets/panel.html", import.meta.url), "utf8");
class Element {
  constructor(tag) {
    this.tag = tag;
    this.attrs = {};
    this.children = [];
    this.value = "";
    this.textContent = "";
  }
  append(...items) {
    this.children.push(...items);
  }
  replaceChildren(...items) {
    this.children = items;
  }
  setAttribute(k, v) {
    this.attrs[k] = v;
  }
  sub(name) {
    const x = new Element(name);
    this.append(x);
    return x;
  }
  createTHead() {
    return this.sub("thead");
  }
  createTBody() {
    return this.sub("tbody");
  }
  insertRow() {
    return this.sub("tr");
  }
  insertCell() {
    return this.sub("td");
  }
  flat() {
    return [this, ...this.children.flatMap((el) => (el instanceof Element ? el.flat() : []))];
  }
  button(name) {
    const el = this.flat().find((x) => x.tag === "button" && x.textContent === name);
    assert.ok(el, name);
    return el;
  }
}
const elements = Object.fromEntries(
  [...html.matchAll(/ id="([a-z]+)"/g)].map(([, id]) => [id, new Element(id)]),
);
const account = {
  id: "mock",
  label: "Work · ABCDEF",
  disabled: false,
  state: "ready",
  models: [{ id: "doubao-auto", key: "9", context: 256000 }],
  usage: { quota: { groups: [{ buckets: [{ description: "50% remaining", remainingFraction: 0.5 }] }] } },
  checkin: {},
};
const state = {
  accounts: [account],
  version: "dev",
  settings: { auto: false, hour: 9, hidden: [], order: [] },
  concurrency: 1,
  today: "2026-01-15",
};
const calls = [];
const ctx = {
  document: { createElement: (tag) => new Element(tag), getElementById: (id) => elements[id] },
  confirm: () => false,
  fetch: async (url, request) => {
    assert.match(url, /^\.\.\/\.\.\/\.\.\/\.\.\/v0\/management\/plugins\/doubaowork\/[a-z]+$/);
    assert.equal(request.redirect, "error");
    assert.equal(request.cache, "no-store");
    assert.equal(request.headers.Authorization, "Bearer example");
    const op = url.split("/").at(-1);
    calls.push(op);
    if (op === "settings") state.settings = JSON.parse(request.body).settings;
    return { ok: true, json: async () => (op === "snapshot" ? state : { mock: "ok" }) };
  },
};
vm.createContext(ctx);
vm.runInContext(html.match(/<script>([\s\S]+?)<\/script>/)[1], ctx);
assert.deepEqual(calls, []);
elements.secret.value = "example";
elements.connection.onsubmit({ preventDefault() {} });
const settle = async () => {
  await new Promise(setImmediate);
  assert.equal(elements.view.inert, false);
  assert.notEqual(elements.message.className, "warn", elements.message.textContent);
};
await settle();
assert.equal(elements.secret.value, "");
assert.deepEqual(calls, ["snapshot"]);
function tab(label) {
  elements.tabs.button(label).onclick();
}
tab("额度");
elements.view.button("查询额度").onclick();
await settle();
assert.deepEqual(calls.slice(-2), ["usage", "snapshot"]);
tab("模型");
elements.view.button("隐藏").onclick();
await settle();
assert.deepEqual(state.settings.hidden, ["doubao-auto"]);
tab("签到");
elements.view.button("批量签到").onclick();
assert.ok(!calls.includes("checkin"));
tab("设置");
elements.view.button("保存设置").onclick();
await settle();
assert.equal(state.settings.auto, false);
state.read_only = true;
await vm.runInContext("run()", ctx);
tab("签到");
assert.equal(elements.view.button("批量签到").disabled, true);
tab("账号");
assert.equal(elements.view.button("禁用").disabled, true);
assert.ok(!html.includes("localStorage") && !html.includes("innerHTML"));
console.log("PASS: 5 panel views, authenticated reads, visibility, consent, read-only mode");
