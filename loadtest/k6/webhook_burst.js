// Webhook burst: 1,000 signed provider deliveries as fast as the edge will
// take them. Measures "webhook ingest -> 200" (SLO p95 <= 150 ms).
//
// Deliveries are Resend-shaped email events signed exactly as Resend signs
// them (Svix scheme), so they pass the real verifier. Their message ids match
// no send, so each one is verified, deduplicated, correlated to nothing and
// recorded as an orphan: the full synchronous ingest path, with no task woken.
//
// Required env:
//   BASE_URL                 e.g. https://api.staging.shadway.com
//   EMAIL_WEBHOOK_SECRET     the "whsec_..." secret of the target's email endpoint
// Optional env:
//   EVENTS (default 1000), VUS (default 100)

import http from 'k6/http';
import crypto from 'k6/crypto';
import encoding from 'k6/encoding';
import { check } from 'k6';
import exec from 'k6/execution';

const BASE_URL = __ENV.BASE_URL;
const SECRET = __ENV.EMAIL_WEBHOOK_SECRET;
const EVENTS = parseInt(__ENV.EVENTS || '1000', 10);
const VUS = parseInt(__ENV.VUS || '100', 10);

export const options = {
  scenarios: {
    burst: {
      executor: 'shared-iterations',
      vus: VUS,
      iterations: EVENTS,
      maxDuration: '2m',
    },
  },
  thresholds: {
    // The ingest SLO. 503s from the provider storm shield are counted as
    // failures here on purpose: a burst the edge sheds is a burst it did not
    // ingest.
    'http_req_duration{scenario:burst}': ['p(95)<150'],
    'checks{check:accepted}': ['rate>0.99'],
  },
};

export function setup() {
  if (!BASE_URL || !SECRET) {
    throw new Error('BASE_URL and EMAIL_WEBHOOK_SECRET are required');
  }
  return { runID: `${Date.now()}` };
}

function sign(id, timestamp, body) {
  const key = encoding.b64decode(SECRET.replace(/^whsec_/, ''));
  const sig = crypto.hmac('sha256', key, `${id}.${timestamp}.${body}`, 'base64');
  return `v1,${sig}`;
}

export default function (data) {
  const n = exec.scenario.iterationInTest;
  const id = `msg_loadtest_${data.runID}_${n}`;
  const timestamp = `${Math.floor(Date.now() / 1000)}`;
  const body = JSON.stringify({
    type: 'email.delivered',
    created_at: new Date().toISOString(),
    data: {
      email_id: `loadtest-${data.runID}-${n}`,
      to: ['loadtest@example.com'],
      subject: 'load test',
      created_at: new Date().toISOString(),
    },
  });
  const res = http.post(`${BASE_URL}/ingress/email`, body, {
    headers: {
      'Content-Type': 'application/json',
      'svix-id': id,
      'svix-timestamp': timestamp,
      'svix-signature': sign(id, timestamp, body),
    },
    tags: { name: 'ingress_email' },
  });
  check(res, { accepted: (r) => r.status === 200 });
}
