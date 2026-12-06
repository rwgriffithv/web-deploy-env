// Simple dependency-free load test for the media server.
//
//   BASE_URL=http://127.0.0.1:8081 TARGET=/healthz CONCURRENCY=20 DURATION=5 npm run load-test
//
// TARGET can be any path, e.g. a public media URL to exercise rate limiting:
//   TARGET=/media/public/<sha256>/original.png
const base = process.env.BASE_URL || "http://127.0.0.1:8081";
const target = process.env.TARGET || "/healthz";
const concurrency = Number(process.env.CONCURRENCY || 20);
const durationSeconds = Number(process.env.DURATION || 5);

const statuses = new Map();
const latencies = [];
const deadline = Date.now() + durationSeconds * 1000;

async function worker() {
  while (Date.now() < deadline) {
    const start = performance.now();
    try {
      const response = await fetch(base + target);
      await response.arrayBuffer();
      statuses.set(response.status, (statuses.get(response.status) ?? 0) + 1);
    } catch {
      statuses.set("error", (statuses.get("error") ?? 0) + 1);
    }
    latencies.push(performance.now() - start);
  }
}

function percentile(values, p) {
  const index = Math.min(Math.floor((p / 100) * values.length), values.length - 1);
  return values[index];
}

await Promise.all(Array.from({ length: concurrency }, worker));

const sorted = [...latencies].sort((a, b) => a - b);
const total = sorted.length;
console.log(`target=${target} concurrency=${concurrency} duration=${durationSeconds}s`);
console.log(`requests=${total} rps=${(total / durationSeconds).toFixed(1)}`);
if (total === 0) {
  console.log("no requests completed");
  console.log("statuses=", Object.fromEntries([...statuses.entries()].sort()));
  process.exit(0);
}
console.log(
  `latency_ms p50=${percentile(sorted, 50).toFixed(1)} p95=${percentile(sorted, 95).toFixed(1)} p99=${percentile(sorted, 99).toFixed(1)} max=${sorted[total - 1].toFixed(1)}`,
);
console.log("statuses=", Object.fromEntries([...statuses.entries()].sort()));
