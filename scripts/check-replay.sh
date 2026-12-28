#!/usr/bin/env bash
# Run from the repository root or an extracted distribution. No server or model is needed.
set -euo pipefail
cli=${1:?pass the path to the opsagent binary}
script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
bash "$script_dir/check-quickstart.sh" "$cli"
config=configs/collect.example.yaml
unset OPSAGENT_COLLECT_PROVIDER OPSAGENT_COLLECT_CASE OPSAGENT_COLLECT_WINDOW_MINUTES OPSAGENT_COLLECT_TIMEOUT

echo "Checking the YAML template"
"$cli" collect -config "$config" -check-config |
  jq -se 'length == 1 and (.[0] |
    (.provider == "memory") and (.case == "slow") and
    (.window_minutes == 15) and (.timeout == "2s") and
    (.sources == {provider:"yaml",case:"yaml",window_minutes:"yaml",timeout:"yaml"}))'

echo "Checking explicit overrides"
export OPSAGENT_COLLECT_CASE=mq OPSAGENT_COLLECT_WINDOW_MINUTES=5 OPSAGENT_COLLECT_TIMEOUT=3s
"$cli" collect -config "$config" -timeout 1s -check-config |
  jq -se 'length == 1 and (.[0] |
    (.case == "mq") and (.sources.case == "env") and
    (.timeout == "1s") and (.sources.timeout == "flag"))'

echo "Checking the five-minute queue snapshot"
"$cli" collect -config "$config" -timeout 1s -at 2026-01-08T14:17:00+08:00 -snapshot |
  jq -se 'length == 1 and (.[0] |
    (.service == "billing-consumer") and (.entry == "mq") and
    (.start == "2026-01-08T06:10:00Z") and (.minutes == 5) and
    (.signals.mq.previous_lag == 50) and (.signals.mq.lag == 90050))'

echo "Checking the offline diagnostic drill"
"$cli" drill -json |
  jq -e 'map(.case) == ["slow", "errors", "mq", "network"] and
    all(.[]; .loop.request_attempts == 0 and .review.request_attempts == 0 and
      .stop == "checks_complete" and (.review.next_check | length > 0))'

echo "Checking bounded offline replanning"
"$cli" replan -json |
  jq -e '.request_attempts == 0 and .stop_reason == "read_budget" and
    (.report.evidence | map(.tool)) == ["api","host","logs","redis","origin"] and
    .pending == ["db","sql"] and (.revisions | length == 2)'

echo "Checking shared evidence, approval replay and offline comparisons"
"$cli" team -json |
  jq -e '(.team.steps | map(.tool)) == ["api","host","logs","redis","db"] and
    .team.steps[2].owners == ["cache","database"] and .team.pending == ["origin","sql"]'
"$cli" skill -decision repeat |
  jq -e '.events == ["approved","duplicate"] and .simulated_tickets == 1'
"$cli" compare |
  jq -e '(.rows | length) == 16 and all(.rows[]; .request_attempts == 0)'

echo "Checking Nginx timing exports against the same two windows"
for sample in timed.jsonl timed.txt; do
  "$cli" diagnose --source nginx --file "$script_dir/../examples/nginx/$sample" \
    --service orders-api --method GET --route '/orders/:id' --duration 30m --json |
    jq -se 'length == 1 and (.[0] |
      [.lines, .filtered, .outside_window] == [7,1,1] and
      [.previous.requests, .previous.errors_5xx, .previous.p95_ms] == [2,0,120] and
      [.current.requests, .current.errors_5xx, .current.p95_ms] == [3,1,3200] and
      .report.missing == ["host","logs","db","sql"] and
      (.report.findings | length) == 0)'
done

echo "Checking aligned, redacted exports with host and database evidence"
fixtures="$script_dir/../examples"
# When testing an extracted archive, require the samples shipped with it.
if [[ -f examples/incident/app.jsonl ]]; then
  fixtures=examples
fi
tmp=$(mktemp -d)
trap 'rm -f "$tmp/app.jsonl" "$tmp/access.jsonl" "$tmp/demo.db" "$tmp/requests.cursor" "$tmp/follow.db" "$tmp/active.log" "$tmp/routes.db" "$tmp/routes.json" "$tmp/routes.err"; rmdir "$tmp"' EXIT
"$cli" redact --source app --file "$fixtures/incident/app.jsonl" --service orders-api >"$tmp/app.jsonl"
"$cli" redact --source nginx --file "$fixtures/nginx/timed.txt" --route '/orders/:id' >"$tmp/access.jsonl"
jq -se 'length == 5 and all(.[]; keys == ["event","service","time"])' "$tmp/app.jsonl"
jq -se 'length == 6 and all(.[]; .uri == "/redacted")' "$tmp/access.jsonl"
"$cli" diagnose --source nginx --file "$tmp/access.jsonl" \
  --service orders-api --duration 30m --end 2026-01-08T10:00:00+08:00 \
  --app-log "$tmp/app.jsonl" --host-file "$fixtures/incident/host.json" \
  --db-snapshot "$fixtures/incident/db.json" --json |
  jq -e '.application.matched == 3 and .application.pool_timeouts == 2 and
    .application.consumer_errors == 0 and .host.cpu_pct == 32 and
    [.report.evidence[].tool] == ["api","host","logs","db","sql"] and
    (.report.missing | length) == 0 and .report.findings[0].sources == ["db","sql"]'

echo "Checking direct child coverage for one sanitized request"
"$cli" explain-trace --file "$fixtures/incidents/device-command-polling/spans.jsonl" \
  --trace aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --service orders --json |
  jq -se 'length == 1 and (.[0] | .service == "orders" and
    [.duration_ms, .direct_children_ms, .uncovered_ms] == [1640,30,1610] and
    [.largest_gaps[].duration_ms] == [800,795,15])'

echo "Checking short samples, aligned with the access log or replayed separately"
"$cli" diagnose --file "$fixtures/nginx/timed.jsonl" --service orders-api \
  --route '/orders/:id' --end 2026-01-08T10:00:00+08:00 \
  --db-snapshot "$fixtures/incident/db.json" --mysql-file "$fixtures/sources/mysql.json" \
  --redis-file "$fixtures/sources/redis.json" --json |
  jq -e '[.samples[].source] == ["mysql","redis"] and
    ([.report.evidence[].tool] | contains(["mysql","redis"])) and
    ([.report.findings[].sources[]] | contains(["mysql","redis"]))'
"$cli" diagnose --source rabbitmq --service billing-consumer \
  --file "$fixtures/sources/rabbitmq.json" --json |
  jq -e '(.evidence | length) == 1 and .evidence[0].values.lag == 350 and
    .findings[0].sources == ["mq"]'

echo "Checking the offline monitor and persistent duplicate suppression"
"$cli" monitor --demo --once --history "$tmp/demo.db" |
  jq -e '.changed and .status == "alert" and .ai_status == "disabled" and
    .notify_status == "disabled" and ([.samples[].source] == ["api","mysql","redis"])'
"$cli" monitor --demo --once --history "$tmp/demo.db" |
  jq -e '(.changed | not) and .status == "alert"'

echo "Checking business outcomes independent of HTTP status"
"$cli" diagnose --source outcomes --service orders-api \
  --file "$fixtures/outcomes/orders.jsonl" --outcome-map "$fixtures/outcomes/orders-map.json" --json |
  jq -e '.matched == 6 and .http_200_failures == 1 and .errors_5xx == 1 and
    .decidable == 4 and .failure_rate == 0.5 and .cancelled == 1 and .unknown == 1'
"$cli" diagnose --source outcomes --service labels \
  --file "$fixtures/outcomes/labels.jsonl" --outcome-map "$fixtures/outcomes/labels-map.json" --json |
  jq -e '.success == 1 and .cancelled == 1 and .failure_rate == 0 and .signals == []'

echo "Checking single-service CRI windows and checkpoint replay"
cri=(--file "$fixtures/cri/requests.cri" --source cri --service orders-api
  --outcome-map "$fixtures/outcomes/orders-map.json" --method POST --route /orders/:id)
"$cli" diagnose "${cri[@]}" --api-p95-ms 1500 --json |
  jq -e '.matched == 3 and .filtered == 1 and .http_200_failures == 1 and
    .stdout == 2 and .stderr == 1 and .p95_ms == 2200 and (.signals | length) == 2'
"$cli" tail "${cri[@]}" --checkpoint "$tmp/requests.cursor" |
  jq -e '.start_offset == 0 and .end_offset > 0 and .result.matched == 3'
"$cli" tail "${cri[@]}" --checkpoint "$tmp/requests.cursor" |
  jq -e '.start_offset == .end_offset and .result == null'

echo "Checking mixed CRI application requests"
"$cli" diagnose --source cri --service orders-api --file "$fixtures/cri/mixed.cri" \
  --cri-request-message request.done --method POST --route /checkout --api-p95-ms 2100 --json |
  jq -e '.matched == 2 and .filtered == 4 and .p95_ms == 2100 and .unknown == 2 and
    .latency_limit == {threshold_ms:2100,at_or_above:1,rate:0.5} and
    .failure_rate == null and .errors_5xx == 0 and (.signals | length) == 1'

echo "Checking the incremental CRI monitor and clean restart"
# Supply adjacent minutes so that crossing a minute boundary cannot
# invalidate this short check. Only the latest closed minute is counted.
jq -nr '((now / 60 | floor) * 60) as $boundary |
  ($boundary - 60, $boundary) as $at |
  (["/checkout",120,200], ["/checkout",2100,200], ["/pay",2100,200], ["/error",100,503]) as $row |
  ($at | todateiso8601) + " stdout F " +
  ({message:"request.done",method:"POST",path:$row[0],duration:$row[1],status:$row[2]} | tojson)' >"$tmp/active.log"
follow=(monitor --live --once --cri-file "$tmp/active.log" --cri-follow --archive-prefix archive-
  --service orders-api --history "$tmp/follow.db" --cri-request-message request.done
  --window 1m --method POST --route /checkout --api-p95-ms 2100)
for changed in true false; do
  "$cli" "${follow[@]}" |
    jq -e --argjson changed "$changed" '.changed == $changed and .status == "alert" and
      .stream.state == "ready" and .stream.matched == 2 and .stream.p95_ms == 2100 and
      .stream.slow_requests == 1 and .stream.slow_rate == 0.5 and .stream.error_5xx_rate == 0'
done

echo "Checking independent route minimums and 5xx alerts below the latency minimum"
# Insufficient samples intentionally yield a JSON report and exit status 1.
rc=0
"$cli" monitor --live --once --cri-file "$tmp/active.log" --cri-follow --archive-prefix archive- \
  --service orders-api --history "$tmp/routes.db" --cri-request-message request.done \
  --window 1m --api-p95-ms 2100 --cri-min-requests 2 \
  --cri-routes 'checkout=POST /checkout,pay=POST /pay,error=POST /error' \
  >"$tmp/routes.json" 2>"$tmp/routes.err" || rc=$?
if [[ $rc != 1 ]] || ! jq -se 'length == 1 and (.[0] |
    .status == "alert" and .missing == ["cri"] and (.cri_routes | length == 3) and
    all(.cri_routes[]; .stream.min_requests == 2 and .stream.state == "ready") and
    (.cri_routes | INDEX(.route_label) |
      [.checkout.status, .checkout.stream.matched, .checkout.stream.p95_ms] == ["alert",2,2100] and
      [.pay.status, .pay.stream.matched, .pay.stream.p95_ms, .pay.signals] == ["incomplete",1,2100,[]] and
      [.error.status, .error.stream.matched, .error.stream.errors_5xx] == ["alert",1,1]))' "$tmp/routes.json"; then
  cat "$tmp/routes.err" >&2
  exit 1
fi
