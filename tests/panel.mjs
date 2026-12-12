// Exercise the embedded panel with a synthetic DOM and a fake same-origin CPA.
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
  flat() {
    return [this, ...this.children.flatMap((el) => (el instanceof Element ? el.flat() : []))];
  }
  text() {
    return this.flat()
      .map((el) => el.textContent)
      .join(" ");
  }
  find(match) {
    const el = this.flat().find(match);
    assert.ok(el, String(match));
    return el;
  }
  button(name) {
    const el = this.flat().find((x) => x.tag === "button" && x.textContent === name);
    assert.ok(el, name);
    return el;
  }
  focus() {
    focused = this;
  }
  scrollIntoView() {}
}
const elements = Object.fromEntries([...html.matchAll(/ id="([a-z]+)"/g)].map(([, id]) => [id, new Element(id)]));
const ids = ["doubao-auto", "doubao-lite", "doubao-other"];
const today = "2026-01-15";
const account = {
  id: "mock",
  label: "Work · ABCDEF",
  disabled: false,
  state: "ready",
  checkin: {},
  models: [
    { id: ids[0], key: "9", context: 256000, efforts: ["high", "max"], default: "high", vision: true },
    { id: ids[1], key: "8", excluded: true },
  ],
  usage: {
    balance: 140,
    quota: {
      subscription: { plan: "Pro" },
      summary: [
        { key: "subscription_0_0", label: "月额度", value: 120, unit: "credits" },
        { key: "bonus_0_0", label: "限时活动", value: 20, unit: "credits" },
        { key: "card_0", label: "礼品卡", value: 3, unit: "uses" },
      ],
      groups: [
        {
          buckets: [
            { window: "月额度", remainingFraction: 0.75 },
            { window: "限时活动", remainingFraction: 0.5 },
            { window: "礼品卡", remainingFraction: 1 },
          ],
        },
      ],
    },
  },
};
const state = {
  accounts: [
    account,
    {
      ...account,
      id: "other",
      label: "Work · OTHER",
      models: [{ id: ids[2] }],
      usage: {},
      checkin: { date: today, result: "checked" },
    },
    { ...account, id: "paused", label: "Work · PAUSED", state: "quota_exhausted", usage: { balance: 0 } },
    { ...account, id: "off", label: "Work · OFF", state: "disabled", disabled: true, usage: { balance: 800 } },
    {
      ...account,
      id: "relogin",
      label: "Work · STALE",
      state: "reauth_required",
      usage: { balance: 200, quota_stale: true },
    },
  ],
  version: "dev",
  settings: { auto: false, hour: 9, hidden: [], order: [ids[0], ids[2], ids[1]] },
  concurrency: 1,
  today,
};
const calls = [];
let focused,
  confirmAction = false,
  fail = false;
const ctx = {
  document: {
    createElement: (tag) => new Element(tag),
    getElementById: (id) => elements[id] || elements.models.flat().find((e) => e.id === id),
  },
  confirm: () => confirmAction,
  fetch: async (url, request) => {
    assert.match(url, /^\.\.\/\.\.\/\.\.\/\.\.\/v0\/management\/plugins\/doubaowork\/[a-z]+$/);
    assert.equal(request.redirect, "error");
    assert.equal(request.cache, "no-store");
    assert.equal(request.credentials, "same-origin");
    assert.equal(request.headers.Authorization, "Bearer example");
    const op = url.split("/").at(-1),
      body = request.body && JSON.parse(request.body);
    assert.equal(request.method, op === "snapshot" ? "GET" : "POST");
    calls.push({ op, body });
    if (fail) return { ok: false, status: 503 };
    if (op === "settings") {
      state.settings = body.settings;
      for (const a of state.accounts) {
        for (const m of a.models) m.hidden = state.settings.hidden.includes(m.id);
        a.models.sort((a, b) => state.settings.order.indexOf(a.id) - state.settings.order.indexOf(b.id));
      }
    }
    return { ok: true, json: async () => (op === "snapshot" ? structuredClone(state) : { mock: "ok" }) };
  },
};
vm.createContext(ctx);
vm.runInContext(html.match(/<script>([\s\S]+?)<\/script>/)[1], ctx);
const {
  secret,
  connection,
  view,
  toolbar,
  summary,
  cards,
  activity,
  models,
  filters,
  sort,
  search,
  sync,
  message,
} = elements;
const settle = async () => {
  await new Promise(setImmediate);
  assert.equal(view.inert, false);
  if (!fail) assert.notEqual(message.className, "warn", message.textContent);
};
assert.deepEqual(calls, []);
secret.value = "example";
connection.onsubmit({ preventDefault() {} });
await settle();
assert.equal(secret.value, "");
assert.equal(connection.hidden, true);
assert.equal(view.hidden, false);
assert.deepEqual(
  calls.map((c) => c.op),
  ["snapshot"],
);
assert.equal(cards.children.length, 5);
assert.match(summary.text(), /140/);
assert.match(summary.text(), /2 \/ 4 个启用账号/);
assert.match(activity.text(), /礼品卡 剩余 3 次/);
assert.match(cards.children[0].text(), /已用 25%/);
assert.equal(cards.children[0].flat().filter((e) => e.tag === "progress").length, 2);
assert.match(models.text(), /high（默认）/);
assert.equal(models.button("配置排除").disabled, true);
assert.equal(cards.children[1].button("签到").disabled, true);
assert.equal(cards.children[3].button("刷新").disabled, true);
const filter = (label) => filters.find((b) => b.tag === "button" && b.textContent.startsWith(label)).onclick();
filter("耗尽");
assert.equal(cards.children.length, 1);
assert.match(cards.text(), /PAUSED/);
assert.equal(summary.find((e) => e.tag === "strong").textContent, "0");
filter("需处理");
assert.equal(summary.find((e) => e.tag === "strong").textContent, "未知");
filter("全部");
search.value = "pro";
search.oninput();
assert.equal(cards.children.length, 1);
search.value = "no-match";
search.oninput();
assert.match(cards.text(), /没有匹配/);
search.value = "";
search.oninput();
sort.onclick();
assert.match(cards.children[0].text(), /OFF/);
sort.onclick();
assert.match(cards.children[0].text(), /PAUSED/);
assert.match(cards.children.at(-1).text(), /STALE/);
sort.onclick();
cards.children[1].button("模型").onclick();
assert.match(models.text(), /doubao-other/);
assert.equal(focused, models);
cards.children[0].button("模型").onclick();
assert.equal(calls.length, 1, "sorting and filters must be local");
toolbar.button("全部签到").onclick();
cards.button("签到").onclick();
cards.button("禁用").onclick();
const auto = () => toolbar.find((e) => e.type === "checkbox");
auto().checked = true;
await auto().onchange();
assert.equal(auto().checked, false);
assert.equal(calls.length, 1, "no writes without consent");
toolbar.button("刷新额度").onclick();
await settle();
assert.deepEqual(calls.at(-2), { op: "usage", body: { ids: ["mock", "other", "paused"] } });
cards.children[0].button("刷新").onclick();
await settle();
assert.deepEqual(calls.at(-2), { op: "usage", body: { ids: ["mock"] } });
models.button("刷新目录").onclick();
await settle();
assert.deepEqual(calls.at(-2), { op: "catalog", body: { ids: ["mock"] } });
models.button("隐藏").onclick();
await settle();
assert.deepEqual(state.settings.hidden, [ids[0]]);
const grip = () => models.find((e) => e.draggable);
grip().onkeydown({ key: "ArrowDown", preventDefault() {} });
await settle();
assert.deepEqual(state.settings.order, [ids[1], ids[2], ids[0]]);
assert.equal(focused.id, "grip-" + ids[0]);
grip().ondragstart({ dataTransfer: { setData() {} } });
models
  .flat()
  .filter((e) => e.ondrop)[1]
  .ondrop({ preventDefault() {} });
await settle();
assert.deepEqual(state.settings.order, [ids[0], ids[2], ids[1]]);
assert.deepEqual(state.settings.hidden, [ids[0]]);
models.button("恢复").onclick();
await settle();
assert.deepEqual(state.settings.hidden, []);
confirmAction = true;
toolbar.button("全部签到").onclick();
await settle();
assert.deepEqual(calls.at(-2), { op: "checkin", body: { ids: ["mock", "paused"], confirm: true } });
auto().checked = true;
await auto().onchange();
assert.equal(state.settings.auto, true);
fail = true;
models.button("隐藏").onclick();
await settle();
assert.match(message.textContent, /503/);
assert.deepEqual(state.settings.hidden, []);
fail = false;
state.read_only = true;
sync.onclick();
await settle();
assert.equal(toolbar.button("全部签到").disabled, true);
assert.equal(auto().disabled, true);
assert.equal(cards.button("禁用").disabled, true);
assert.equal(models.button("隐藏").disabled, true);
assert.equal(models.button("恢复默认").disabled, true);
assert.equal(
  models.flat().some((e) => e.draggable || e.ondrop),
  false,
);
assert.equal(
  toolbar.flat().some((e) => e.tag === "a" || e.type === "file"),
  false,
);
state.accounts = [];
sync.onclick();
await settle();
assert.match(cards.text(), /尚未接入/);
assert.equal(toolbar.button("刷新额度").disabled, true);
assert.ok(!html.includes("localStorage") && !html.includes("innerHTML"));
console.log(
  "PASS: single-page dashboard, isolated quotas, filters, consent, drag/keyboard order, read-only and error states",
);
