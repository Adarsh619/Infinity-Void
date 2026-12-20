// Open-loop baseline: 500 req/s for 30s against the bench route.
// Start the stack with the bench override (no preauth, limit too high to hit):
//   docker compose -f deploy/compose/docker-compose.yml -f deploy/compose/docker-compose.bench.yml up -d --build
// k6 runs from Docker inside the compose network (no local install needed):
//   Get-Content test/load/basic.js -Raw | docker run --rm -i --network infinity-void_default -e BASE_URL=http://gateway:8080 grafana/k6 run -
// Direct-to-upstream comparison (gateway overhead = difference):
//   ... -e BASE_URL=http://echo:5678 ...
import http from 'k6/http';
import { check } from 'k6';

const BASE_URL = __ENV.BASE_URL || 'http://gateway:8080';

export const options = {
  scenarios: {
    baseline: {
      executor: 'constant-arrival-rate', // open loop: avoids coordinated omission
      rate: 500,
      timeUnit: '1s',
      duration: '30s',
      preAllocatedVUs: 50,
      maxVUs: 200,
    },
  },
  thresholds: {
    'http_req_duration{expected_response:true}': ['p(99)<50'],
    checks: ['rate>0.99'],
    dropped_iterations: ['count==0'], // k6 could not keep the arrival rate: results invalid
  },
  summaryTrendStats: ['p(50)', 'p(95)', 'p(99)', 'max'],
};

export default function () {
  // A random id per request: each takes the full allowed path (new local + Valkey bucket).
  const res = http.get(`${BASE_URL}/api/bench`, {
    headers: { 'X-Bench-Id': `${__VU}-${__ITER}-${Math.random()}` },
  });
  check(res, { 'status 200': (r) => r.status === 200 });
}
