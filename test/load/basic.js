// Open-loop baseline: 500 req/s for 30s.
// k6 is run from Docker inside the compose network (no local install needed):
//   docker run --rm -i --network infinity-void_default -e BASE_URL=http://gateway:8080 grafana/k6 run - < test/load/basic.js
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
  },
  summaryTrendStats: ['p(50)', 'p(95)', 'p(99)', 'max'],
};

export default function () {
  // A fresh API key per request: every call takes the full allowed path
  // (local bucket + Valkey Lua script), never the cheap 429 path.
  const res = http.get(`${BASE_URL}/api/partner`, {
    headers: { 'X-API-Key': `bench-${__VU}-${__ITER}` },
  });
  check(res, { 'status 200': (r) => r.status === 200 });
}
