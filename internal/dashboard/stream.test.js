// Run with node --test internal/dashboard/stream.test.js. No server or network required.
const assert = require("node:assert/strict");
const {readFileSync} = require("node:fs");
const {test} = require("node:test");
const vm = require("node:vm");

// Exercise the actual dashboard rendering functions with a text-only DOM.
class Element {
  constructor(tag) { this.tagName = tag; }
  children = [];
  dataset = {};
  setAttribute(name, value) { this[name] = value; }
  append(...items) { this.children.push(...items); }
  replaceChildren(...items) { this.children = items; }
  set textContent(value) { this.replaceChildren(String(value)); }
  get textContent() { return this.children.map(x => x.textContent ?? x).join(" "); }
  addEventListener() {}
  querySelector() { return new Element(); }
  querySelectorAll(selector) {
    return this.children.flatMap(child => [
      ...(child.className === selector.slice(1) ? [child] : []),
      ...(child.querySelectorAll?.(selector) || [])
    ]);
  }
}
const elements = new Map();
function getElementById(id) {
  if (!elements.has(id)) elements.set(id, new Element());
  return elements.get(id);
}
const dashboard = vm.createContext({
  document: {getElementById, querySelector: getElementById, createElement: tag => new Element(tag), createElementNS: (_, tag) => new Element(tag)},
  Option: class { constructor(text, value) { this.text = text; this.value = value; } },
  AbortController, setInterval() {}, setTimeout() {}, clearTimeout() {}, fetch: () => new Promise(() => {})
});
vm.runInContext(readFileSync(__dirname + "/dashboard.js", "utf8"), dashboard);

const stream = {
  state: "ready", window_minutes: 5, matched: 20, p95_ms: 160,
  slow_requests: 1, threshold_ms: 2100, errors_5xx: 0, backlog_bytes: 0, pending_files: 0
};

test("latest and detail show rates over matched requests, then clear on old data", () => {
  dashboard.showLatest({stream});
  dashboard.showDetail({stream});
  for (const id of ["stream", "detail"]) {
    const text = getElementById(id).textContent;
    assert.match(text, /5 分钟窗口.*匹配请求 20 P95 160 ms/);
    assert.match(text, /耗时 ≥ 2100 ms 1 5.00% HTTP 5xx 0 0.00%/);
  }
  dashboard.showLatest(undefined);
  dashboard.showDetail({});
  assert.equal(getElementById("stream").textContent, "");
  assert.doesNotMatch(getElementById("detail").textContent, /增量监控/);
});

test("missing data cannot appear healthy or imply zero error rates", () => {
  for (const state of ["empty", "partial", "unavailable", "catching_up", "stale"]) {
    dashboard.showLatest({stream: {...stream, state, matched: 0, p95_ms: 0, backlog_bytes: 320}});
    const text = getElementById("stream").textContent;
    assert.doesNotMatch(text, /已追平|%|NaN/);
    assert.match(text, /P95 —/);
    assert.match(text, state === "unavailable" ? /积压 — B/ : /积压 320 B/);
  }
});

test("a gap stays visible after catch-up, even if current samples are valid", () => {
  dashboard.showLatest({stream: {...stream, state: "history_gap", history_gap: true, gap_reason: "truncated"}});
  const text = getElementById("stream").textContent;
  assert.match(text, /历史可能不完整.*文件截断.*仅统计已读取的请求/);
  assert.doesNotMatch(text, /已追平/);
});

test("a missing count, a tiny positive rate and an unrecognized gap stay distinct", () => {
  dashboard.showLatest({stream: {...stream, matched: 600000, errors_5xx: 1,
    slow_requests: null, history_gap: true, gap_reason: "<img src=x>"}});
  const text = getElementById("stream").textContent;
  assert.match(text, /原因未知.*耗时 ≥ 2100 ms — HTTP 5xx 1 <0.01%/);
  assert.doesNotMatch(text, /<img/);
});

test("other requests imply activity in the file, never a verdict about this endpoint", () => {
  const idle = {...stream, state: "idle", other_requests: 17};
  dashboard.showLatest({stream: idle});
  dashboard.showDetail({stream: idle});
  for (const id of ["stream", "detail"]) {
    const text = getElementById(id).textContent;
    assert.match(text, /最近完整分钟未见本接口请求.*P95 —.*同文件其他请求 17 条/);
    assert.doesNotMatch(text, /%|已追平|正常|故障|中断/);
  }
  for (const state of ["stale", "empty"]) {
    dashboard.showLatest({stream: {...stream, state, other_requests: 0}});
    assert.match(getElementById("stream").textContent, /其他请求 0 条.*无法判断日志是否中断/);
  }
});

test("latest and history render read-only triage as text, including long unbroken values", () => {
  const known = "<img src=x onerror=alert(1)>" + "a".repeat(2048);
  const triage = {known, unknown: "数据库耗时待查", next_check: "核对连接等待时间"};
  dashboard.showLatest({stream: {...stream, triage}});
  dashboard.showDetail({stream: {...stream, triage}});
  for (const id of ["stream", "detail"]) {
    const text = getElementById(id).textContent;
    assert.ok(text.includes("已知 " + known + " 待确认 数据库耗时待查 下一项只读核查 核对连接等待时间"));
  }
});

test("partial triage skips invalid fields and legacy records clear previous notes", () => {
  dashboard.showLatest({stream: {...stream, triage: {known: " ", unknown: [], next_check: "核对归档"}}});
  const latest = getElementById("stream");
  assert.match(latest.textContent, /下一项只读核查 核对归档/);
  assert.doesNotMatch(latest.textContent, /已知|待确认/);
  dashboard.showLatest({stream});
  assert.doesNotMatch(latest.textContent, /只读核查|其他请求|undefined|NaN/);
});

const multi = {
  service: "orders-api", id: "event-1", status: "alert",
  cri_routes: [
    {route_label: "lookup", status: "incomplete", stream: {...stream, state: "idle", other_requests: 7}},
    {route_label: "checkout", status: "alert", changed: true, signals: ["接口偏慢"], notify_status: "failed",
      stream: {...stream, triage: {next_check: "核对交易耗时"}}}
  ]
};

test("scoped route states, metrics, notices and triage in latest and history", () => {
  dashboard.showLatest(multi);
  dashboard.showDetail(multi);
  for (const id of ["stream", "detail"]) {
    const rows = getElementById(id).querySelectorAll(".cri-route");
    assert.equal(rows.length, 2);
    const [idle, slow] = rows;
    assert.match(idle.textContent, /lookup 数据不全.*其他请求 7 条/);
    assert.doesNotMatch(idle.textContent, /160 ms|接口偏慢|核对交易耗时|%/);
    assert.match(slow.textContent, /checkout 告警 20 次 · P95 160 ms 通知 发送失败.*接口偏慢.*核对交易耗时/);
    assert.equal(idle.open, false);
    assert.equal(slow.open, true);
  }
});

test("preserve open aliases on a refresh and remove route rows on legacy input", () => {
  dashboard.showLatest(multi);
  const container = getElementById("stream");
  const rows = container.querySelectorAll(".cri-route");
  rows[0].open = true;
  rows[1].open = false;
  dashboard.showLatest({...multi, cri_routes: multi.cri_routes.slice().reverse()});
  const [slow, idle] = container.querySelectorAll(".cri-route");
  assert.equal(idle.open, true);
  assert.equal(slow.open, false);
  dashboard.showLatest({stream});
  assert.equal(container.querySelectorAll(".cri-route").length, 0);
  assert.doesNotMatch(container.textContent, /checkout|lookup/);
});

test("history hints prioritize the route that changed, search and status match one route", () => {
  const routes = [{...multi.cri_routes[1], changed: false}, {route_label: "pay", status: "recovered", changed: true}];
  assert.equal(dashboard.routeHint(routes), "pay · 已恢复");
  assert.match(dashboard.routeHint(routes, "check", "alert"), /^checkout · 告警/);
  getElementById("query").value = "LOOKUP";
  dashboard.showDetail(multi);
  assert.equal(getElementById("detail").querySelectorAll(".cri-route")[0].open, true);
  getElementById("query").value = "";
  assert.equal(dashboard.matchesEvent(multi, "lookup", "alert"), false);
  assert.equal(dashboard.matchesEvent(multi, "lookup", "incomplete"), true);
  assert.equal(dashboard.matchesEvent(multi, "orders-api", "incomplete"), true);
  assert.equal(dashboard.matchesEvent(multi, "check", "alert"), true);
});

function historyHints(record, query = "") {
  getElementById("query").value = query;
  vm.runInContext("row => { historyRows = [row]; render(); }", dashboard)(record);
  getElementById("query").value = "";
  return getElementById("events").querySelectorAll(".hint").map(h => h.textContent);
}

test("shared partial history names the log, not the first route or its notification", () => {
  const record = {...multi, status: "incomplete", cri_tail_event: "partial", notify_status: "sent",
    cri_routes: multi.cri_routes.map(r => ({route_label: r.route_label, status: "incomplete",
      stream: {state: "partial"}, notify_status: "skipped"}))};
  assert.deepEqual(historyHints(record), ["共享日志末行连续两轮未写完"]);
  dashboard.showLatest(record);
  dashboard.showDetail(record);
  for (const id of ["stream", "detail"]) {
    const panel = getElementById(id);
    assert.match(panel.textContent, /共享日志末行连续两轮未写完/);
    for (const row of panel.querySelectorAll(".cri-route")) {
      assert.match(row.textContent, /等待末行写完 通知 已跳过/);
      assert.doesNotMatch(row.textContent, /已发送/);
    }
  }
  assert.match(getElementById("detail").textContent, /本轮通知汇总　已发送/);
  dashboard.showLatest({...record, cri_tail_event: undefined});
  assert.doesNotMatch(getElementById("stream").textContent, /连续两轮/);
});

test("completing a shared line keeps real route changes separate and clears on legacy data", () => {
  const record = {...multi, cri_tail_event: "complete", notify_status: "failed"};
  assert.deepEqual(historyHints(record, "lookup"), ["共享日志末行已补齐", "checkout · 告警"]);
  const steady = {...record, cri_routes: record.cri_routes.map(r => ({...r, changed: false}))};
  assert.deepEqual(historyHints(steady), ["共享日志末行已补齐"]);
  dashboard.showLatest(record);
  dashboard.showDetail(record);
  for (const id of ["stream", "detail"]) {
    const panel = getElementById(id);
    assert.match(panel.textContent, /共享日志末行已补齐.*checkout 告警.*通知 发送失败/);
    assert.doesNotMatch(panel.textContent, /已恢复/);
  }
  const legacy = {...steady, cri_tail_event: undefined};
  assert.deepEqual(historyHints(legacy), ["checkout · 告警"]);
  dashboard.showLatest(legacy);
  dashboard.showDetail(legacy);
  for (const id of ["stream", "detail"]) assert.doesNotMatch(getElementById(id).textContent, /共享日志/);
});

test("eight routes keep untrusted text literal, missing metrics absent and gap notices shared", () => {
  const label = "<img src=x onerror=alert(1)>";
  const routes = Array.from({length: 8}, (_, i) => ({route_label: "r" + i, stream}));
  routes[0] = {route_label: label, signals: [label]};
  routes[1].stream = {state: "history_gap", history_gap: true};
  dashboard.showLatest({cri_routes: routes, notify_status: "sent"});
  const rows = getElementById("stream").querySelectorAll(".cri-route");
  assert.equal(rows.length, 8);
  assert.ok(rows[0].textContent.includes(label));
  assert.match(rows[0].textContent, /缺少采样/);
  assert.doesNotMatch(rows[0].textContent, /%|0 ms|undefined|NaN/);
  assert.match(rows[1].textContent, /历史可能不完整 共享通知 已发送/);
});

test("narrow screens show all latest route summaries before opening a chart", () => {
  dashboard.showLatest({stream});
  dashboard.matchMedia = () => ({matches: true});
  try {
    dashboard.showLatest({cri_routes: [multi.cri_routes[0], {...multi.cri_routes[1],
      stream: {...stream, errors_5xx: 2}}]});
    const rows = getElementById("stream").querySelectorAll(".cri-route");
    assert.ok(rows.every(r => !r.open));
    assert.match(rows[1].children[0].textContent, /5xx 10.00%/);
  } finally {
    delete dashboard.matchMedia;
  }
});

const minute = {route_label: "default", state: "ready", matched: 2, p50_ms: 0, p95_ms: 5, p99_ms: 7,
  slow_requests: 1, errors_5xx: 0};
const point = (end, ...routes) => ({end: new Date(Date.UTC(2026, 0, 1, 0, end)).toISOString(), routes});
function trend(routes, selected = "default") {
  const select = getElementById("trend-route");
  select.parentElement = new Element();
  select.value = selected;
  dashboard.showTrend({incidents: [], cri_trend: routes});
}

test("UTC minute chart keeps measured zeroes and breaks lines at gaps without inventing observations", () => {
  trend([point(1, minute), point(2, minute), point(4, minute), point(5, {...minute, state: "partial"}), point(6, minute)]);
  const rows = getElementById("trend-rows").children;
  assert.equal(rows.length, 6);
  assert.match(rows[0].textContent, /2026-01-01 00:06:00 UTC 2 0 5 7 1 0 已采样/);
  assert.match(rows[1].textContent, /— — — — — — 等待末行写完/);
  assert.match(rows[3].textContent, /00:03:00 UTC — — — — — — 未记录/);
  const marks = getElementById("plot").children[1].children;
  assert.equal(marks.filter(m => m.class === "gap").length, 2);
  assert.equal(marks.filter(m => m.tagName === "line" && m.class === "p95").length, 1);
  assert.equal(marks.filter(m => m.tagName === "circle" && m.class === "p50" && m.cy === 128).length, 4);
});

test("rolling sample protection does not suppress minute values or HTTP errors", () => {
  const low = {...stream, min_requests: 21, errors_5xx: 1};
  dashboard.showLatest({stream: low});
  dashboard.showDetail({cri_routes: [{route_label: "cart", stream: low, status: "alert"}, multi.cri_routes[0]]});
  for (const id of ["stream", "detail"]) {
    assert.match(getElementById(id).textContent, /滚动窗口样本不足（20\/21 次）.*仍检查 5xx.*HTTP 5xx 1 5.00%/);
  }
  dashboard.showLatest({stream: {...low, min_requests: 20}});
  assert.doesNotMatch(getElementById("stream").textContent, /样本不足/);
  trend([point(1, {...minute, matched: 1})]);
  assert.match(getElementById("trend-rows").textContent, /1 0 5 7 1 0 已采样/);
});

test("read-only history, late corrections and route selection use the last sixty clock minutes", () => {
  const second = {...minute, route_label: "pay", p95_ms: 6};
  trend([point(1, minute), point(61, minute, second)], "pay");
  assert.equal(getElementById("trend-rows").children.length, 60);
  assert.match(getElementById("trend-rows").children[0].textContent, /01:01:00 UTC 2 0 6 7/);
  dashboard.showTrend({incidents: [], cri_trend: [point(61, minute, second), point(61, minute, {...second, state: "idle"})]});
  assert.equal(getElementById("trend-route").value, "pay");
  assert.match(getElementById("trend-rows").textContent, /本分钟未见目标请求/);
  getElementById("trend-route").value = "default";
  dashboard.drawTrend();
  assert.match(getElementById("trend-rows").textContent, /2 0 5 7 1 0 已采样/);
  for (const state of ["partial", "idle", "empty", "history_gap", "stale", "unavailable", "catching_up"]) {
    const p = dashboard.minutePoint({rows: [{...minute, state}]}, "default");
    assert.equal(p.values, null);
    assert.equal(p.requests, null);
  }
});

test("switching to legacy journals removes CRI-only columns and keeps Nginx sample rules", () => {
  trend([point(1, minute)]);
  getElementById("trend-route").value = "/health";
  dashboard.showTrend({incidents: [{samples: [{source: "api", start: point(0).end, end: point(1).end,
    route_ranking: {min_requests: 3, rows: [{template: "/health", requests: 2, p50_ms: 0, p95_ms: 7, p99_ms: 9}]}}]}]});
  assert.equal(getElementById("trend-head").children.length, 6);
  assert.match(getElementById("trend-rows").textContent, /2 0 7 9 低样本/);
  dashboard.showTrend({incidents: []});
  assert.equal(getElementById("trend").hidden, true);
  assert.equal(getElementById("plot").children.length, 0);
});
