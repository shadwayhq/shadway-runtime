import { timingSafeEqual } from "node:crypto";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import { redact, Session, type Limits } from "./session.ts";
import { Code, WireError, type Action, type Expect } from "./wire.ts";

export interface Options {
  token: string;
  limits: Limits;
  idleMs: number;
  log?: (line: Record<string, unknown>) => void;
}

const MAX_BODY = 1 << 20;

// Registry owns every attached session on this instance. The runtime reaches
// it over loopback from the same Cloud Run instance that holds the
// operation's lease, so it never needs cross-instance routing.
export class Registry {
  private readonly sessions = new Map<string, Session>();
  private readonly opts: Options;
  private readonly reaper: NodeJS.Timeout;

  constructor(opts: Options) {
    this.opts = opts;
    // A lease that moved to another instance leaves this connection behind;
    // dropping idle connections keeps two sidecars from both answering the
    // same session's dialogs and popups.
    this.reaper = setInterval(() => void this.reap(), Math.min(15000, opts.idleMs / 2));
    this.reaper.unref();
  }

  async reap(): Promise<void> {
    const now = Date.now();
    for (const [id, s] of this.sessions) {
      if (now - s.lastUsed > this.opts.idleMs || !s.connected) {
        this.sessions.delete(id);
        await s.detach();
        this.opts.log?.({ event: "reaped", session: id });
      }
    }
  }

  async attach(id: string, cdpURL: string, lease: string): Promise<void> {
    const cur = this.sessions.get(id);
    if (cur && cur.connected && cur.cdpURL === cdpURL) {
      // A new lease supersedes the old one; the old holder's calls now fail
      // with lease_mismatch instead of racing the new holder.
      cur.lease = lease;
      cur.lastUsed = Date.now();
      return;
    }
    if (cur) {
      this.sessions.delete(id);
      await cur.detach();
    }
    this.sessions.set(id, await Session.attach(id, cdpURL, lease, this.opts.limits));
  }

  async detach(id: string, lease: string): Promise<boolean> {
    const cur = this.sessions.get(id);
    if (!cur) return true;
    if (cur.lease !== lease) return false;
    this.sessions.delete(id);
    await cur.detach();
    return true;
  }

  get(id: string, lease: string): Session {
    const s = this.sessions.get(id);
    if (!s || !s.connected) throw new WireError(Code.sessionUnknown, 404, "session is not attached");
    if (s.lease !== lease) throw new WireError(Code.leaseMismatch, 409, "another lease holds this session");
    return s;
  }

  async close(): Promise<void> {
    clearInterval(this.reaper);
    for (const s of this.sessions.values()) await s.detach();
    this.sessions.clear();
  }
}

export function serve(opts: Options): { server: Server; registry: Registry } {
  const registry = new Registry(opts);
  const want = Buffer.from(`Bearer ${opts.token}`);

  const server = createServer(async (req, res) => {
    const started = Date.now();
    let status = 200;
    let verb = "";
    let session = "";
    let phases: Record<string, number> | undefined;
    let failure: string | undefined;
    try {
      const url = new URL(req.url ?? "/", "http://browserd");
      if (req.method === "GET" && url.pathname === "/healthz") return send(res, 200, { ok: true });
      const got = Buffer.from(req.headers.authorization ?? "");
      if (got.length !== want.length || !timingSafeEqual(got, want)) throw new WireError(Code.unauthorized, 401, "bad token");

      const m = /^\/v1\/sessions\/([A-Za-z0-9_-]{1,128})\/([a-z_]+)$/.exec(url.pathname);
      if (!m || req.method !== "POST") throw new WireError(Code.badRequest, 404, "no such route");
      session = m[1]!;
      verb = m[2]!;
      const body = await readBody(req);
      const lease = str(body.lease);

      switch (verb) {
        case "attach":
          await registry.attach(session, str(body.cdp_url), lease);
          return send(res, 200, { ok: true });
        case "detach":
          return send(res, 200, { ok: await registry.detach(session, lease) });
      }

      const s = registry.get(session, lease);
      const sensitive = body.sensitive === true;
      const out = await s.serial(async () => {
        switch (verb) {
          case "observe":
            return s.observe({ screenshot: body.screenshot === true, sensitive });
          case "describe":
            return { element: await s.describe(str(body.snapshot_id), str(body.ref)) };
          case "act":
            return s.act(str(body.snapshot_id), body.action as Action, { sensitive });
          case "frame":
            return s.frame();
          case "keepalive":
            await s.keepAlive();
            return { ok: true };
          case "read_text":
            return { text: await s.readText(optStr(body.snapshot_id), optStr(body.ref), sensitive) };
          case "protected_fill": {
            const value = str(body.value);
            body.value = undefined;
            return s.protectedFill(str(body.snapshot_id), str(body.ref), body.expect as Expect, value);
          }
          default:
            throw new WireError(Code.badRequest, 404, `unknown verb ${verb}`);
        }
      });
      send(res, 200, out);
      phases = (out as { phases_ms?: Record<string, number> }).phases_ms;
    } catch (e) {
      const we = e instanceof WireError ? e : new WireError("internal", 500, redact(String((e as Error)?.message ?? e).split("\n")[0]!).slice(0, 300));
      status = we.status;
      // protected_fill failures never echo their message: it could carry a
      // fragment of Playwright's call log, which names the filled value.
      const message = verb === "protected_fill" && !(e instanceof WireError) ? "protected fill failed" : we.message;
      send(res, we.status, { error: { code: we.code, message } });
      // The error text is logged for everything but protected fills, whose
      // messages could carry the value. Bodies are never logged.
      if (verb !== "protected_fill") failure = `${we.code}: ${we.message}`;
    } finally {
      // Request bodies are never logged: they carry typed text and, for
      // protected_fill, vault plaintext.
      opts.log?.({ verb, session, status: res.statusCode || status, ms: Date.now() - started, phases, error: failure });
    }
  });
  return { server, registry };
}

function send(res: ServerResponse, status: number, body: unknown): void {
  if (res.headersSent) return;
  const data = JSON.stringify(body);
  res.writeHead(status, { "content-type": "application/json", "content-length": Buffer.byteLength(data) });
  res.end(data);
}

async function readBody(req: IncomingMessage): Promise<Record<string, unknown>> {
  const chunks: Buffer[] = [];
  let size = 0;
  for await (const c of req) {
    size += (c as Buffer).length;
    if (size > MAX_BODY) throw new WireError(Code.badRequest, 413, "body too large");
    chunks.push(c as Buffer);
  }
  if (size === 0) return {};
  try {
    const v = JSON.parse(Buffer.concat(chunks).toString("utf8"));
    if (v && typeof v === "object" && !Array.isArray(v)) return v as Record<string, unknown>;
  } catch {}
  throw new WireError(Code.badRequest, 400, "body must be a JSON object");
}

function str(v: unknown): string {
  return typeof v === "string" ? v : "";
}

function optStr(v: unknown): string | undefined {
  return typeof v === "string" && v !== "" ? v : undefined;
}
