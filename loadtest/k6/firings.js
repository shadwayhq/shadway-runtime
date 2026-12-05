// Firing rate: 5,000 standing-job firings per hour. PLACEHOLDER.
//
// Standing jobs and their triggers are not built yet (plan section 5). This
// script fixes the load shape now so the nightly run can switch it on by
// pointing FIRING_URL at the trigger endpoint once it exists. Until then it
// skips every iteration and passes.
//
// It will measure "webhook ingest -> firing started" (SLO p95 <= 5 s) and
// schedule jitter (SLO p95 <= 60 s) once firings report their start.
//
// Optional env:
//   BASE_URL, API_KEY, FIRING_URL (path under BASE_URL), RATE_PER_HOUR (default 5000), DURATION (default 10m)

import http from 'k6/http';
import { check } from 'k6';

const BASE_URL = __ENV.BASE_URL;
const API_KEY = __ENV.API_KEY;
const FIRING_URL = __ENV.FIRING_URL;
const RATE_PER_HOUR = parseInt(__ENV.RATE_PER_HOUR || '5000', 10);

export const options = {
  scenarios: {
    firings: {
      executor: 'constant-arrival-rate',
      rate: RATE_PER_HOUR,
      timeUnit: '1h',
      duration: __ENV.DURATION || '10m',
      preAllocatedVUs: 20,
    },
  },
};

export default function () {
  if (!FIRING_URL) {
    return; // placeholder: no trigger endpoint yet
  }
  const res = http.post(`${BASE_URL}${FIRING_URL}`, JSON.stringify({ source: 'loadtest' }), {
    headers: { Authorization: `Bearer ${API_KEY}`, 'Content-Type': 'application/json' },
    tags: { name: 'fire' },
  });
  check(res, { accepted: (r) => r.status >= 200 && r.status < 300 });
}
