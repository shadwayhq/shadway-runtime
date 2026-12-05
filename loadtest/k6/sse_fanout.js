// SSE fan-out: 1,000 concurrent workspace event streams while a driver creates
// events. Measures "SSE event latency" (SLO p95 <= 1 s): the time from an
// event's occurred_at to the moment a stream receives it.
//
// k6 has no SSE client in core. Build k6 with the xk6-sse extension:
//   go install go.k6.io/xk6/cmd/xk6@latest
//   xk6 build --with github.com/phymbert/xk6-sse
//
// Required env:
//   BASE_URL          e.g. https://api.staging.shadway.com
//   API_KEY           a test-mode secret key for a load-test workspace
//   AGENT_ID          an agent in that workspace the driver starts jobs with
// Optional env:
//   STREAMS (default 1000), DURATION (default 5m), EVENT_RATE (default 5 per second)
//
// Run the load generator on a host whose clock is NTP-synced with the API:
// latency is measured against the server's occurred_at.

import http from 'k6/http';
import sse from 'k6/x/sse';
import { check } from 'k6';
import { Trend, Counter } from 'k6/metrics';

const BASE_URL = __ENV.BASE_URL;
const API_KEY = __ENV.API_KEY;
const AGENT_ID = __ENV.AGENT_ID;
const STREAMS = parseInt(__ENV.STREAMS || '1000', 10);
const DURATION = __ENV.DURATION || '5m';
const EVENT_RATE = parseInt(__ENV.EVENT_RATE || '5', 10);

const latency = new Trend('sse_event_latency', true);
const received = new Counter('sse_events_received');

export const options = {
  scenarios: {
    streams: {
      executor: 'constant-vus',
      vus: STREAMS,
      duration: DURATION,
      exec: 'stream',
    },
    driver: {
      executor: 'constant-arrival-rate',
      rate: EVENT_RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: 10,
      exec: 'drive',
      startTime: '30s', // let every stream connect first
    },
  },
  thresholds: {
    sse_event_latency: ['p(95)<1000'],
    'checks{check:stream opened}': ['rate>0.99'],
  },
};

const auth = { Authorization: `Bearer ${API_KEY}` };

export function setup() {
  if (!BASE_URL || !API_KEY || !AGENT_ID) {
    throw new Error('BASE_URL, API_KEY and AGENT_ID are required');
  }
}

// stream holds one workspace stream open for the rest of the test and records
// each event's delivery latency.
export function stream() {
  const res = sse.open(`${BASE_URL}/v1/events/stream`, { headers: auth }, (client) => {
    client.on('event', (event) => {
      if (!event.data) {
        return; // heartbeat comment
      }
      const body = JSON.parse(event.data);
      if (body.occurred_at) {
        latency.add(Date.now() - Date.parse(body.occurred_at));
        received.add(1);
      }
    });
    client.on('error', (e) => console.warn(`stream error: ${e.error()}`));
  });
  check(res, { 'stream opened': (r) => r && r.status === 200 });
}

// drive creates a job, which appends mandate events to the workspace stream.
export function drive() {
  const res = http.post(
    `${BASE_URL}/v1/mandates`,
    JSON.stringify({ agent: AGENT_ID, objective: 'Load test: do nothing and finish.' }),
    { headers: { ...auth, 'Content-Type': 'application/json' }, tags: { name: 'create_mandate' } },
  );
  check(res, { 'job created': (r) => r.status === 200 || r.status === 201 });
}
