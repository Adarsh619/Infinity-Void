// Open-loop baseline: 500 req/s for 30s.
// NOTE: written for Phase 1. Since Phase 2a, /api/partner needs a known API key
// and a 50/s per-IP preauth applies, so this now measures 401/429 paths.
// Needs a bench route (Phase 2c) before re-running.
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
  // Phase 1: a fresh key per request took the full allowed path. See the NOTE at the top.
  const res = http.get(`${BASE_URL}/api/partner`, {
    headers: { 'X-API-Key': `bench-${__VU}-${__ITER}` },
  });
  check(res, { 'status 200': (r) => r.status === 200 });
}
