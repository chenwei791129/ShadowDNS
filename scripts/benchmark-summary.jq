# Render one benchmark result.json as Markdown for the GitHub job summary.

def fixed: if . == null then "n/a" else . * 100 | round / 100 end;
def ms: if . == null then "n/a" else . / 1e6 | fixed end;
def percent: if . == null then "n/a" else "\(fixed)%" end;
def row: "| " + (map(tostring) | join(" | ")) + " |";
def header: row, (map("---") | row);

def measurement($name):
  select(. != null) | .throughput.client as $c
  | [$name, (.startup_ns | ms), ($c.completed_qps | fixed), ($c.p50_ns | ms),
     ($c.p95_ns | ms), ($c.p99_ns | ms), ($c.io_errors // "n/a")] | row;
def capacity:
  select(. != null)
  | ["capacity (verified lower bound)", "n/a", (.lower_bound_qps | fixed),
     "n/a", "n/a", "n/a", "n/a"] | row;
def reload: measurement("reload \(.reload.change_percent)%");

def measurements:
  .suite as $suite | .result
  | (["Measurement", "Startup (ms)", "QPS", "P50 (ms)", "P95 (ms)", "P99 (ms)",
      "I/O errors"] | header),
    (if $suite == "all" then
       (.startup | measurement("startup")),
       (.throughput | measurement("throughput")),
       (.capacity | capacity),
       (.reload[]? | reload)
     elif .failed_suite then empty # No metrics, only the reason below.
     elif $suite == "capacity" then capacity
     elif $suite == "reload" then reload
     else measurement($suite) end);

def comparison:
  (["Scenario", "Mode", "Verdict", "QPS", "P99", "Idle RSS", "Active RSS",
    "CPU", "Startup"] | header),
  (.result.summaries[]
   | [.scenario, .mode, .verdict, (.qps_percent | percent),
      (.p99_percent | percent), (.idle_rss_percent | percent),
      (.active_rss_percent | percent), (.cpu_percent | percent),
      (.startup_percent | percent)] | row);

def reasons:
  [.result.reasons[]?,
   (.. | objects | .invalid_reasons[]?, (.continuity_reason // empty))]
  | unique[];

"\n## \(.suite): \(.status)\n",
([.. | objects | .dataset? // empty | select(.profile)][0] // empty
 | "Profile `\(.profile)`, mode `\(.mode)`, seed `\(.seed)`.\n"),
(if .suite == "compare" then comparison else measurements end),
"",
(reasons | "- `\(.)`")
