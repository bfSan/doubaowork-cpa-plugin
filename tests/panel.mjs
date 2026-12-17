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
  prepend(...items) {
    this.children.unshift(...items);
  }
  showModal() {
    this.open = true;
  }
  close() {
    this.open = false;
  }
  setCustomValidity(error) {
    this.error = error;
  }
  reportValidity() {
    return !this.error;
  }
  replaceChildren(...items) {
    this.children = items;
  }
  setAttribute(k, v) {
    this.attrs[k] = v;
  }
  getAttribute(k) {
    return this.attrs[k] ?? null;
  }
  removeAttribute(k) {
    delete this.attrs[k];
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
const elements = Object.fromEntries(
  [...html.matchAll(/ id="([a-z]+)"/g)].map(([, id]) => [id, new Element(id)]),
);
const ids = ["doubao-auto", "doubao-lite", "doubao-other"];
const today = "2026-01-15";
const month = { start: "2026-01-01T00:00:00Z", end: "2100-01-01T00:00:00Z", used: 40, total: 160 };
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
    activity: {status: "available"},
    balance: 140,
    monthly: month,
    quota_at: "2026-01-15T00:00:00Z",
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
    { ...account, id: "paused", label: "Work · PAUSED", state: "quota_exhausted", usage: { balance: 0, activity: {status: "available"} } },
    {
      ...account,
      id: "off",
      label: "Work · OFF",
      state: "disabled",
      disabled: true,
      usage: { balance: 800 },
    },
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
  max_prompt_kib: 224,
  today,
};
const calls = [];
const system = {
  matches: true,
  addEventListener(name, fn) {
    assert.equal(name, "change");
    this.changed = fn;
  },
};
const host = new Element("html");
const frame = { document: { documentElement: host } };
const win = {
  parent: frame,
  matchMedia: () => system,
  scrollY: 123,
  scrollTo(x, y) {
    assert.deepEqual([x, y], [0, 123]);
  },
};
let themeChange, clearNotice;
let focused,
  confirmAction = false,
  fail = false;
const ctx = {
  window: win,
  clearTimeout() {
    clearNotice = null;
  },
  setTimeout(fn) {
    clearNotice = fn;
    return 1;
  },
  MutationObserver: class {
    constructor(fn) {
      themeChange = fn;
    }
    observe(el, options) {
      assert.equal(el, host);
      assert.equal(String(options.attributeFilter), "data-theme");
    }
  },
  document: {
    get activeElement() {
      return focused;
    },
    documentElement: new Element("html"),
    createElement: (tag) => new Element(tag),
    createElementNS: (ns, tag) => Object.assign(new Element(tag), { namespaceURI: ns }),
    getElementById: (id) =>
      elements[id] ||
      Object.values(elements)
        .flatMap((e) => e.flat())
        .find((e) => e.id === id),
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
    if (fail === true || fail === op) return { ok: false, status: 503 };
    if (op === "activity") state.accounts[0].usage.activity = {status: "available"};
    if (op === "rename") {
      const a = state.accounts.find((a) => a.id === body.ids[0]);
      a.alias = body.alias;
      a.label = a.alias || "Work · " + a.id.toUpperCase();
    }
    if (op === "effort") {
      const a = state.accounts.find((a) => a.id === body.ids[0]);
      a.models.find((m) => m.id === body.model).override = body.effort;
    }
    if (op === "settings") {
      state.settings = body.settings;
      for (const a of state.accounts) {
        for (const m of a.models) m.hidden = (state.settings.hidden || []).includes(m.id);
        const order = state.settings.order || [];
        a.models.sort((a, b) => order.indexOf(a.id) - order.indexOf(b.id));
      }
    }
    return { ok: true, json: async () => (op === "snapshot" ? structuredClone(state) : { mock: "ok" }) };
  },
};
vm.createContext(ctx);
const [theme, main] = [...html.matchAll(/<script>([\s\S]+?)<\/script>/g)].map((m) => m[1]);
const themeValue = () => ctx.document.documentElement.getAttribute("data-theme");
vm.runInContext(theme, ctx);
assert.equal(themeValue(), "light", "CPA paper wins over OS dark mode");
for (const value of ["white", "dark", "light"]) {
  host.setAttribute("data-theme", value);
  themeChange();
  assert.equal(themeValue(), value);
}
win.parent = win;
vm.runInContext(theme, ctx);
assert.equal(themeValue(), "dark");
system.matches = false;
system.changed();
assert.equal(themeValue(), "light");
win.parent = {
  get document() {
    throw new Error("isolated frame");
  },
};
vm.runInContext(theme, ctx);
assert.equal(themeValue(), "light");
vm.runInContext(main, ctx);
const {
  secret,
  connection,
  view,
  toolbar,
  summary,
  cards,
  activity,
  info,
  dialog,
  manage,
  refine,
  overview,
  models,
  filters,
  sort,
  search,
  sync,
  message,
} = elements;
const settle = async () => {
  await new Promise(setImmediate);
  assert.ok(!view.inert && !sync.disabled);
  if (!fail) assert.notEqual(message.className, "warn", message.textContent);
};
assert.deepEqual(calls, []);
secret.value = "example";
connection.onsubmit({ preventDefault() {} });
await settle();
assert.equal(secret.value, "");
assert.equal(connection.hidden, true);
assert.equal(view.hidden, false);
assert.equal(elements.feedback.hidden, false);
clearNotice();
assert.equal(elements.feedback.hidden, true, "success feedback is transient");
assert.deepEqual(
  calls.map((c) => c.op),
  ["snapshot", "usage", "snapshot"],
);
assert.deepEqual(calls[1].body, {ids: ["mock", "other", "paused"]});
const entryCalls = calls.length;
assert.equal(cards.children.length, 5);
assert.match(summary.text(), /140/);
assert.match(summary.text(), /2 \/ 4 个启用账号/);
assert.match(activity.text(), /礼品卡 剩余 3 次/);
const meters = (el) => el.flat().filter((e) => e.tag === "progress");
assert.equal(meters(summary).length, 0, "no monthly aggregate with missing windows or coverage bar");
assert.match(summary.text(), /分账号展示/);
assert.equal(meters(cards.children[0]).length, 1);
assert.equal(
  meters(cards.children[0])[0].value,
  0.25,
  "use the individual window, not the aggregate balance",
);
cards.children[0].button("详情").onclick();
assert.ok(dialog.open);
assert.match(info.text(), /已用 25%/);
assert.equal(meters(info).length, 2, "do not draw progress for individual cards");
elements.close.onclick();
assert.equal(dialog.open, false);
assert.match(models.text(), /high（默认）/);
assert.match(models.text(), /256K/);
const params = () => models.flat().filter((e) => e.id?.startsWith("params-"));
const all = () => models.find((e) => e.id === "parameters");
assert.equal(params().length, 2);
assert.ok(params().every((e) => e.hidden));
models.find((e) => e.attrs["aria-controls"] === "params-" + ids[0]).onclick();
assert.ok(!params()[0].hidden && all().indeterminate);
all().checked = true;
all().onchange();
assert.ok(params().every((e) => !e.hidden));
all().checked = false;
all().onchange();
assert.ok(params().every((e) => e.hidden));
assert.equal(models.button("配置排除").disabled, true);
assert.equal(cards.children[1].button("已签到").disabled, true);
assert.ok(!cards.children[3].flat().some((e) => ["刷新", "签到"].includes(e.textContent)));
const filter = (label) =>
  filters.find((b) => b.tag === "button" && b.textContent.startsWith(label)).onclick();
filter("耗尽");
assert.equal(cards.children.length, 1);
assert.match(cards.text(), /PAUSED/);
assert.equal(summary.find((e) => e.tag === "strong").textContent, "0");
filter("需处理");
assert.match(summary.text(), /额度刷新失败/);
assert.equal(meters(summary).length, 0);
assert.ok(!refine.hidden, "filtering down to one account must keep search controls");
filter("已禁用");
assert.equal(models.getAttribute("data-account"), "off");
filter("全部");
assert.equal(models.getAttribute("data-account"), "mock", "restore catalog after filtering");
search.value = "pro";
search.oninput();
assert.equal(cards.children.length, 1);
assert.equal(meters(summary)[0].value, 0.25);
search.value = "no-match";
search.oninput();
assert.match(cards.text(), /没有匹配/);
cards.button("清空筛选").onclick();
assert.equal(search.value, "");
assert.equal(cards.children.length, 5);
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
assert.equal(calls.length, entryCalls, "sorting and filters must be local");
toolbar.button("全部签到").onclick();
cards.button("签到").onclick();
cards.button("禁用").onclick();
const auto = () => activity.find((e) => e.type === "checkbox");
auto().checked = true;
await auto().onchange();
assert.equal(auto().checked, false);
assert.equal(calls.length, entryCalls, "no writes without consent");
assert.match(elements.version.textContent, /224 KiB/);
assert.doesNotMatch(elements.version.textContent, /清理|耗尽/);
const edit = (id) => cards.find((e) => e.id === "rename-" + id);
const input = () => info.find((e) => e.type === "text");
const submitName = () => info.find((e) => e.tag === "form").onsubmit({ preventDefault() {} });
edit("off").onclick();
assert.ok(dialog.open);
assert.equal(focused, input());
input().value = "测".repeat(33);
submitName();
assert.ok(dialog.open && input().error);
elements.close.onclick();
assert.equal(calls.length, entryCalls);
toolbar.button("刷新额度").onclick();
assert.ok(!view.inert);
assert.equal(toolbar.button("刷新额度").attrs["aria-busy"], "true");
activity.button("签到与活动").onclick();
toolbar.button("刷新额度").onclick();
assert.equal(calls.length, entryCalls + 1, "no overlapping requests");
await settle();
assert.equal(activity.button("签到与活动").attrs["aria-expanded"], "true");
assert.deepEqual(calls.at(-2), { op: "usage", body: { ids: ["mock", "other", "paused"] } });
cards.children[0].button("刷新").onclick();
await settle();
assert.deepEqual(calls.at(-2), { op: "usage", body: { ids: ["mock"] } });
models.button("刷新目录").onclick();
await settle();
assert.deepEqual(calls.at(-2), { op: "catalog", body: { ids: ["mock"] } });
edit("off").onclick();
input().value = "  备用 <img>  ";
submitName();
await settle();
assert.deepEqual(calls.at(-2), { op: "rename", body: { ids: ["off"], alias: "备用 <img>" } });
assert.equal(focused, edit("off"));
assert.match(cards.text(), /备用 <img>/);
assert.match(models.find((e) => e.id === "catalog").text(), /备用 <img>/);
search.value = "备用";
search.oninput();
assert.equal(cards.children.length, 1);
search.value = "off";
search.oninput();
assert.equal(cards.children.length, 1);
edit("off").onclick();
assert.equal(input().value, "备用 <img>");
input().value = "";
submitName();
await settle();
assert.match(cards.text(), /Work · OFF/);
search.value = "";
search.oninput();
const strength = () => models.find((e) => e.id === "effort-" + ids[0]);
assert.equal(strength().value, "high");
assert.deepEqual(
  strength().children.map((o) => o.value),
  ["high", "max"],
);
strength().focus();
strength().value = "max";
strength().onchange();
await settle();
assert.deepEqual(calls.at(-2), { op: "effort", body: { ids: ["mock"], model: ids[0], effort: "max" } });
assert.equal(focused, strength());
assert.equal(strength().value, "max");
fail = "effort";
strength().value = "high";
strength().onchange();
await settle();
assert.equal(strength().value, "max");
fail = false;
params()[0].button("跟随模型").onclick();
await settle();
assert.equal(strength().value, "high");
assert.equal(calls.at(-2).body.effort, "");
models.find((e) => e.id === "model-" + ids[0]).onclick();
models.button("隐藏").focus();
models.button("隐藏").onclick();
await settle();
assert.deepEqual(state.settings.hidden, [ids[0]]);
assert.equal(focused, models.button("恢复"));
assert.ok(!params()[0].hidden, "expanded row persists after saving");
const grip = () => models.find((e) => e.draggable);
grip().onkeydown({ key: "ArrowDown", preventDefault() {} });
await settle();
assert.deepEqual(state.settings.order, [ids[1], ids[2], ids[0]]);
assert.equal(focused.id, "grip-" + ids[0]);
assert.ok(!params()[1].hidden, "expanded state follows the model");
grip().ondragstart({ dataTransfer: { setData() {} } });
models
  .flat()
  .filter((e) => e.ondrop)[1]
  .ondrop({ preventDefault() {} });
await settle();
assert.deepEqual(state.settings.order, [ids[0], ids[2], ids[1]]);
assert.deepEqual(state.settings.hidden, [ids[0]]);
params()[0].button("↓ 下移").onclick();
await settle();
assert.deepEqual(state.settings.order, [ids[1], ids[2], ids[0]]);
params()[1].button("↑ 上移").onclick();
await settle();
assert.deepEqual(state.settings.order, [ids[0], ids[2], ids[1]]);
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
assert.equal(clearNotice, null, "errors stay visible");
elements.dismiss.onclick();
assert.equal(elements.feedback.hidden, true);
assert.deepEqual(state.settings.hidden, []);
fail = "snapshot";
models.button("隐藏").onclick();
await settle();
assert.match(message.textContent, /设置已保存。面板未更新/);
assert.deepEqual(state.settings.hidden, [ids[0]]);
fail = false;
sync.onclick();
await settle();
models.button("恢复默认").onclick();
await settle();
assert.deepEqual(state.settings.hidden, []);
assert.deepEqual(state.settings.order, []);
assert.ok(!models.flat().some((e) => e.textContent === "恢复默认"));
state.settings.order = [...ids];
state.read_only = true;
sync.onclick();
await settle();
assert.equal(toolbar.button("全部签到").disabled, true);
assert.equal(auto().disabled, true);
assert.equal(cards.button("禁用").disabled, true);
assert.ok(!cards.flat().some((e) => e.id?.startsWith("rename-")));
assert.ok(!models.flat().some((e) => e.id?.startsWith("effort-")));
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
async function load(accounts) {
  state.accounts = accounts;
  const before = calls.length;
  sync.onclick();
  await settle();
  assert.deepEqual(calls.slice(before), [{ op: "snapshot", body: undefined }], "never auto-refresh or sign");
}
filter("耗尽");
search.value = "not-this-one";
const solo = { ...account, usage: {}, checkin: { date: today, result: "no_campaign" } };
state.settings.order = state.settings.hidden = null;
await load([solo]);
assert.equal(overview.className, "stack solo");
assert.ok(refine.hidden && toolbar.hidden && !search.value && !manage.children.length);
assert.equal(cards.children.length, 1);
assert.ok(!models.flat().some((e) => e.tag === "select"));
assert.equal(summary.button("刷新额度").disabled, false, "read-only still allows explicit queries");
assert.match(summary.text(), /暂无额度快照/);
assert.doesNotMatch(summary.text(), /未知|0%|总余额 0/);
assert.equal(meters(summary).length, 0);
assert.match(activity.text(), /待检查活动/);
assert.doesNotMatch(activity.text(), /已签到 0|待签到/);
assert.ok(!activity.flat().some((e) => e.textContent === "签到"));
assert.equal(auto().disabled, true);
assert.equal(cards.button("禁用").disabled, true);
assert.ok(!models.flat().some((e) => e.draggable || e.ondrop));
state.read_only = false;
await load([{ ...solo, usage: {activity: {status: "no_campaign"}} }]);
assert.match(activity.text(), /当前没有可用的签到入口/);
assert.ok(!activity.flat().some((e) => e.textContent === "签到"));
await load([{ ...solo, usage: {activity: {status: "startup_ready"}} }]);
assert.match(activity.text(), /暂未查到今日签到记录/);
assert.ok(!activity.button("签到").disabled);
assert.doesNotMatch(activity.text(), /不再重复/);
await activity.button("检查活动").onclick();
assert.equal(calls.at(-2).op, "activity");
assert.match(activity.text(), /今日可签到/);
assert.ok(!activity.button("签到").disabled);
await load([{ ...account, checkin: {date: today, result: "unverified"} }]);
assert.ok(!activity.flat().some((e) => e.textContent === "签到"));
assert.match(activity.text(), /未验证/);
assert.ok(!activity.button("检查活动").disabled);
await load([{ ...solo, usage: {activity: {status: "already", points: 200}} }]);
assert.match(activity.text(), /今日已签到 · \+200 点/);
assert.ok(!activity.flat().some((e) => e.textContent === "签到"));
await load([{ ...solo, checkin: {date: today, result: "already", points: 400} }]);
assert.match(activity.text(), /今日已签到 · \+400 点/);
await load([{ ...solo, usage: { monthly: month } }]);
assert.equal(meters(summary)[0].value, 0.25);
assert.match(summary.text(), /未返回/);
assert.ok(manage.flat().some((e) => e.type === "file"));
assert.ok(manage.flat().some((e) => e.href === "./login"));
await load([{ ...solo, usage: { ...account.usage, quota_stale: true } }]);
assert.match(summary.text(), /上次余额 140/);
assert.equal(meters(summary).length, 0);
assert.equal(summary.button("重新查询").disabled, false);
cards.button("账号详情").onclick();
assert.equal(meters(info).length, 0);
elements.close.onclick();
await load([{ ...solo, usage: { balance: 0 } }]);
assert.equal(summary.find((e) => e.tag === "strong").textContent, "0");
assert.equal(meters(summary).length, 0, "zero does not imply a known window");
assert.doesNotMatch(cards.text(), /额度耗尽/);
await load([{ ...solo, state: "quota_exhausted", usage: { balance: 0, monthly: { ...month, used: 160 } } }]);
assert.match(cards.text(), /已暂停调度/);
assert.equal(meters(summary)[0].value, 1);
const second = {
  ...account,
  id: "more",
  usage: { balance: 1540, monthly: { ...month, used: 60, total: 1540 } },
};
await load([account, second]);
assert.equal(meters(summary)[0].value, 100 / 1700, "sum amounts, not percentages");
assert.match(summary.text(), /1,680/);
await load([account, second, { ...solo, id: "missing", usage: { balance: 0 } }]);
assert.equal(meters(summary).length, 0, "require a window for every enabled account");
await load([
  account,
  second,
  { ...solo, id: "disabled", state: "disabled", disabled: true, usage: { balance: 200 } },
]);
assert.equal(meters(summary)[0].value, 100 / 1700, "disabled accounts do not affect the scope");
assert.match(summary.text(), /1,680/);
second.usage.monthly.start = "2026-02-01T00:00:00Z";
await load([account, second]);
assert.equal(meters(summary).length, 0, "do not combine distinct periods");
assert.equal(meters(cards).length, 2);
const partial = { used: 10, total: 50 };
await load([account, { ...second, usage: { monthly: partial } }]);
assert.equal(meters(summary).length, 0, "period boundaries must be known for aggregation");
assert.equal(meters(cards).length, 2);
await load([{ ...solo, usage: { monthly: { ...partial, end: "2001-01-01T00:00:00Z" } } }]);
assert.equal(meters(summary).length, 0, "do not reuse expired windows");
await load([{ ...solo, usage: { quota: account.usage.quota } }]);
assert.match(summary.text(), /未返回总余额/);
assert.equal(meters(summary).length, 0, "do not reverse engineer amounts from a quota bucket");
await load([account]);
activity.button("签到").onclick();
await settle();
assert.deepEqual(calls.at(-2), { op: "checkin", body: { ids: ["mock"], confirm: true } });
state.accounts = [];
sync.onclick();
await settle();
assert.match(cards.text(), /尚未接入/);
assert.ok(toolbar.hidden && summary.hidden && models.hidden);
assert.doesNotMatch(html, /原生工具接管|识别并确认|预览工具声明|待确认授权|配置连接器|个人 MCP|兼容模式|id="native"/);
assert.ok(calls.every(({op}) => !["native", "preview", "discover", "connector"].includes(op)));
console.log("PASS: no tool switch, preview, binding or connector requests");
async function enter(accounts) {
  vm.runInContext("epoch++; data = null;", ctx);
  state.accounts = accounts;
  secret.value = "example";
  const start = calls.length;
  await connection.onsubmit({preventDefault() {}});
  return calls.slice(start);
}
fail = "usage";
assert.deepEqual((await enter([account])).map((c) => c.op), ["snapshot", "usage"]);
assert.match(summary.text(), /140/);
assert.match(message.textContent, /503/);
fail = false;
assert.equal((await enter([{...account, state: "cooldown"}])).length, 1);
const batches = await enter(Array.from({length:41}, (_,i) => ({...account, id:"mock"+i})));
assert.deepEqual(batches.map((c) => c.op), ["snapshot", "usage", "usage", "snapshot"]);
assert.deepEqual(batches.slice(1,3).map((c) => c.body.ids.length), [40,1]);
console.log("PASS: refresh on entry, retained snapshot after failure, cooldown, batch limit, no automatic claim");
assert.ok(!html.includes("localStorage") && !html.includes("innerHTML"));
console.log(
  "PASS: host/OS theme, solo and multi, quota windows, filters, consent, rename, effort, model details and order, read-only and feedback",
);
