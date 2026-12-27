// Run with node --test internal/dashboard/stream.test.js. No server or network required.
const assert = require("node:assert/strict");
const {readFileSync} = require("node:fs");
const {test} = require("node:test");
const vm = require("node:vm");

// Exercise the actual dashboard rendering functions with a text-only DOM.
class Element {
  children = [];
  append(...items) { this.children.push(...items); }
  replaceChildren(...items) { this.children = items; }
  set textContent(value) { this.replaceChildren(String(value)); }
  get textContent() { return this.children.map(x => x.textContent ?? x).join(" "); }
  addEventListener() {}
  querySelector() { return new Element(); }
}
const elements = new Map();
function getElementById(id) {
  if (!elements.has(id)) elements.set(id, new Element());
  return elements.get(id);
}
const dashboard = vm.createContext({
  document: {getElementById, createElement: () => new Element()},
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
