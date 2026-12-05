import { spawn, type ChildProcess } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, existsSync } from "node:fs";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { extname, join, resolve } from "node:path";
import { serve } from "../src/server.ts";
import { defaultLimits, type Limits } from "../src/session.ts";

export const FIXTURES = resolve(import.meta.dirname, "../../evals/browser/fixtures");
const TOKEN = "test-token-0123456789";

function chromePath(): string {
  const candidates = [
    process.env.CHROME_PATH,
    "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
    "/usr/bin/google-chrome",
    "/usr/bin/chromium",
  ].filter(Boolean) as string[];
  const hit = candidates.find((p) => existsSync(p));
  if (!hit) throw new Error("set CHROME_PATH to a Chrome or Chromium binary");
  return hit;
}

// staticServer serves the fixtures. Two of them on different hosts give the
// checkout page a genuinely cross-origin card iframe.
async function staticServer(host: string): Promise<{ server: Server; origin: string }> {
  const types: Record<string, string> = { ".html": "text/html", ".js": "text/javascript" };
  const server = createServer((req, res) => {
    const path = join(FIXTURES, new URL(req.url ?? "/", "http://x").pathname);
    if (!path.startsWith(FIXTURES) || !existsSync(path)) {
      res.writeHead(404).end();
      return;
    }
    res.writeHead(200, { "content-type": types[extname(path)] ?? "text/plain" }).end(readFileSync(path));
  });
  await new Promise<void>((r) => server.listen(0, host, r));
  return { server, origin: `http://${host}:${(server.address() as AddressInfo).port}` };
}

export interface Harness {
  originA: string;
  originB: string;
  cdpURL: string;
  logs: string[];
  call: (session: string, verb: string, body: Record<string, unknown>) => Promise<{ status: number; body: any }>;
  close: () => Promise<void>;
}

export async function start(limits: Partial<Limits> = {}, idleMs = 120_000): Promise<Harness> {
  const a = await staticServer("127.0.0.1");
  const b = await staticServer("localhost");
  const dir = mkdtempSync(join(tmpdir(), "browserd-chrome-"));
  const chrome: ChildProcess = spawn(chromePath(), [
    "--headless=new", "--remote-debugging-port=0", `--user-data-dir=${dir}`, "--no-first-run",
    "--no-default-browser-check", "--window-size=1280,800",
    // CI runners restrict the user namespaces Chrome's sandbox needs.
    ...(process.env.CI ? ["--no-sandbox"] : []),
    "about:blank",
  ], { stdio: ["ignore", "ignore", "pipe"] });
  const cdpURL = await new Promise<string>((res, rej) => {
    let buf = "";
    chrome.stderr!.on("data", (d) => {
      buf += d;
      const m = /DevTools listening on (ws:\/\/\S+)/.exec(buf);
      if (m) res(m[1]!);
    });
    chrome.on("exit", () => rej(new Error("chrome exited: " + buf)));
  });
  const logs: string[] = [];
  const { server, registry } = serve({ token: TOKEN, limits: { ...defaultLimits, ...limits }, idleMs, log: (l) => logs.push(JSON.stringify(l)) });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  const base = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
  return {
    originA: a.origin,
    originB: b.origin,
    cdpURL,
    logs,
    call: async (session, verb, body) => {
      const res = await fetch(`${base}/v1/sessions/${session}/${verb}`, {
        method: "POST",
        headers: { authorization: `Bearer ${TOKEN}`, "content-type": "application/json" },
        body: JSON.stringify(body),
      });
      return { status: res.status, body: await res.json() };
    },
    close: async () => {
      await registry.close();
      server.close();
      a.server.close();
      b.server.close();
      chrome.kill();
      await new Promise((r) => chrome.once("exit", r));
      rmSync(dir, { recursive: true, force: true });
    },
  };
}

// Client wraps one attached session with the verbs the tests use.
export class Client {
  readonly h: Harness;
  readonly id: string;
  lease: string;
  constructor(h: Harness, id: string, lease = "lease-1") {
    this.h = h;
    this.id = id;
    this.lease = lease;
  }
  attach() {
    return this.h.call(this.id, "attach", { cdp_url: this.h.cdpURL, lease: this.lease });
  }
  async observe(extra: Record<string, unknown> = {}) {
    const r = await this.h.call(this.id, "observe", { lease: this.lease, ...extra });
    if (r.status !== 200) throw new Error(`observe ${r.status} ${JSON.stringify(r.body)}`);
    return r.body;
  }
  async act(snapshot_id: string, action: Record<string, unknown>, extra: Record<string, unknown> = {}) {
    const r = await this.h.call(this.id, "act", { lease: this.lease, snapshot_id, action, ...extra });
    if (r.status !== 200) throw new Error(`act ${r.status} ${JSON.stringify(r.body)}`);
    return r.body;
  }
  async describe(snapshot_id: string, ref: string) {
    const r = await this.h.call(this.id, "describe", { lease: this.lease, snapshot_id, ref });
    if (r.status !== 200) throw new Error(`describe ${r.status} ${JSON.stringify(r.body)}`);
    return r.body.element;
  }
  async text(): Promise<string> {
    const r = await this.h.call(this.id, "read_text", { lease: this.lease });
    return r.body.text ?? "";
  }
  async goto(url: string) {
    const o = await this.observe();
    return this.act(o.snapshot_id, { kind: "navigate", url });
  }
}

// refOf finds the ref of the first node matching role and name in a rendered tree.
export function refOf(tree: string, role: string, name: string, nth = 0): string {
  const re = new RegExp(`- ${role} ${JSON.stringify(name).replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}[^\\n]*\\[ref=(f?\\d*e\\d+)\\]`, "g");
  const all = [...tree.matchAll(re)].map((m) => m[1]!);
  if (!all[nth]) throw new Error(`no ${role} "${name}" in:\n${tree}`);
  return all[nth]!;
}

// target builds the expect digest the runtime would send, from describe.
export async function target(c: Client, snapshotID: string, ref: string) {
  const el = await c.describe(snapshotID, ref);
  return { ref, expect: { role: el.role, name: el.name, frame_origin: el.frame_origin } };
}
