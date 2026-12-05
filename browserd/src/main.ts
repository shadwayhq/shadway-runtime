import { createServer } from "node:http";
import { serve } from "./server.ts";
import { defaultLimits } from "./session.ts";

const token = process.env.BROWSERD_TOKEN ?? "";
if (token.length < 16) {
  console.error("browserd: BROWSERD_TOKEN must be set (16+ characters)");
  process.exit(2);
}

// Loopback only: vault plaintext crosses this socket, so it must never be
// reachable from outside the instance.
const host = "127.0.0.1";
const port = Number(process.env.BROWSERD_PORT ?? 8095);
const idleMs = Number(process.env.BROWSERD_IDLE_MS ?? 120_000);

const { server, registry } = serve({
  token,
  limits: defaultLimits,
  idleMs,
  log: (line) => console.log(JSON.stringify({ t: new Date().toISOString(), ...line })),
});

server.listen(port, host, () => console.log(JSON.stringify({ event: "listening", host, port })));

// Cloud Run probes a sidecar through the instance's interface, not loopback,
// so health gets its own listener on all interfaces. It answers /healthz and
// nothing else: the API stays loopback-only. It reports healthy once the API
// socket is listening.
const healthPort = Number(process.env.BROWSERD_HEALTH_PORT ?? 0);
const health = createServer((req, res) => {
  const ok = req.method === "GET" && req.url === "/healthz" && server.listening;
  res.writeHead(ok ? 200 : 404, { "content-type": "application/json" }).end(ok ? '{"ok":true}' : "{}");
});
if (healthPort > 0) {
  health.listen(healthPort, "0.0.0.0", () => console.log(JSON.stringify({ event: "health_listening", port: healthPort })));
}

const stop = async () => {
  health.close();
  server.close();
  await registry.close();
  process.exit(0);
};
process.on("SIGTERM", stop);
process.on("SIGINT", stop);
