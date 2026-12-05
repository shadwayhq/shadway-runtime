import { chromium, type Browser, type BrowserContext, type Dialog, type ElementHandle, type Locator, type Page } from "playwright-core";
import { hiddenLocator, installMask, markHidden } from "./mask.ts";
import { clipText, describeElement, readPageText, readViewport, settleDOM, type SettleResult, type Viewport } from "./scripts.ts";
import { frameOf, index, redactEditable, render, sameName, scope, toPageSpace, treeHash, type AriaNode, type RefEntry } from "./snapshot.ts";
import { Code, WireError, type Action, type ActResult, type DialogView, type ElementInfo, type Expect, type FrameResult, type Observation, type Tab } from "./wire.ts";

export interface Limits {
  actionMs: number;
  navigationMs: number;
  snapshotMs: number;
  settleQuietMs: number;
  settleCapMs: number;
  treeChars: number;
  textChars: number;
}

export const defaultLimits: Limits = {
  actionMs: 5000,
  navigationMs: 30000,
  snapshotMs: 10000,
  settleQuietMs: 300,
  settleCapMs: 2000,
  treeChars: 24000,
  textChars: 12000,
};

// frameQuality keeps a replay frame near 100 KB at a laptop viewport while
// page text stays legible.
const frameQuality = 70;

interface Held {
  dialog: Dialog;
  page: Page;
  actId: string;
}

interface Live {
  id: string;
  page: Page;
  refs: Map<string, RefEntry>;
}

// DIALOG is what a page call resolves to when a dialog opened while it ran.
// An open dialog pauses the page's JavaScript, so the call itself would hang
// until its timeout; racing it against the dialog keeps every verb prompt.
const DIALOG = Symbol("dialog");
type Raced<T> = T | typeof DIALOG;

// Session is one Steel browser attached over CDP. It holds only soft state (a
// connection, the live snapshot, a held dialog); losing it costs a re-attach
// and a fresh observation, never correctness, because the runtime's ledger is
// the source of truth.
export class Session {
  readonly id: string;
  readonly cdpURL: string;
  lease: string;
  lastUsed = Date.now();

  private browser: Browser;
  private context: BrowserContext;
  private active: Page;
  private readonly tabs = new WeakMap<Page, string>();
  private readonly openers = new WeakMap<Page, Page | null>();
  // viewports holds each tab's size from its last observation; a tab's
  // window does not resize under a fixed-size vendor session.
  private readonly viewports = new WeakMap<Page, Viewport>();
  // centred holds the tabs whose pointer browserd last put at the centre and
  // nothing has moved since.
  private readonly centred = new WeakSet<Page>();
  private nextTab = 1;
  private seq = 0;
  private live?: Live;
  private held?: Held;
  private dialogWake!: () => void;
  private dialogOpened!: Promise<typeof DIALOG>;
  private inFlightAct = "";
  private acting = false;
  private openedDuringAct?: Page;
  private queue: Promise<unknown> = Promise.resolve();
  private readonly limits: Limits;

  private constructor(id: string, cdpURL: string, lease: string, browser: Browser, context: BrowserContext, limits: Limits) {
    this.id = id;
    this.cdpURL = cdpURL;
    this.lease = lease;
    this.browser = browser;
    this.context = context;
    this.limits = limits;
    this.resetDialogSignal();
    for (const p of context.pages()) this.track(p, null);
    context.on("page", (p) => {
      // Popups report their opener asynchronously; record it so closing the
      // popup can return to the page that opened it.
      this.track(p, null);
      void p.opener().then((o) => this.openers.set(p, o), () => {});
      if (this.acting) this.openedDuringAct = p;
    });
    const open = context.pages().filter((p) => !p.isClosed());
    this.active = open[0]!;
  }

  static async attach(id: string, cdpURL: string, lease: string, limits: Limits): Promise<Session> {
    let browser: Browser;
    try {
      browser = await chromium.connectOverCDP(cdpURL, { timeout: limits.navigationMs });
    } catch (e) {
      // Playwright's call log shows which step of the connect stalled, which
      // is the evidence a failed attach needs. The endpoint carries the
      // vendor key, so every credential is redacted first.
      throw new WireError(Code.attachFailed, 502, redact(String((e as Error)?.message ?? e)).slice(0, 1500));
    }
    const context = browser.contexts()[0] ?? (await browser.newContext());
    if (context.pages().length === 0) await context.newPage();
    // Masking is armed before the session is handed to anyone, so no page it
    // ever shows a person is drawn unmasked.
    await installMask(context);
    return new Session(id, cdpURL, lease, browser, context, limits);
  }

  // detach disconnects without closing the remote browser: Steel owns the
  // session's lifetime, and another instance may attach after a lease moves.
  async detach(): Promise<void> {
    this.live = undefined;
    await this.browser.close().catch(() => {});
  }

  get connected(): boolean {
    return this.browser.isConnected();
  }

  // serial runs verbs one at a time. The runtime drives a session from one
  // lease holder, but a retried HTTP request must not interleave with the
  // original.
  serial<T>(fn: () => Promise<T>): Promise<T> {
    const run = this.queue.then(fn, fn);
    this.queue = run.catch(() => {});
    this.lastUsed = Date.now();
    return run;
  }

  private track(p: Page, opener: Page | null): void {
    if (this.tabs.has(p)) return;
    this.tabs.set(p, `t${this.nextTab++}`);
    this.openers.set(p, opener);
    p.on("dialog", (d) => this.onDialog(p, d));
    p.on("close", () => this.onClose(p));
  }

  private onDialog(page: Page, dialog: Dialog): void {
    if (this.held) {
      // Chrome shows one dialog at a time per page; a second from another tab
      // is dismissed rather than silently stacked behind the first.
      void dialog.dismiss().catch(() => {});
      return;
    }
    this.held = { dialog, page, actId: this.inFlightAct };
    this.live = undefined;
    this.dialogWake();
  }

  private onClose(page: Page): void {
    if (this.live?.page === page) this.live = undefined;
    if (this.held?.page === page) {
      this.held = undefined;
      this.resetDialogSignal();
    }
    if (this.active !== page) return;
    const opener = this.openers.get(page);
    const open = this.context.pages().filter((p) => !p.isClosed());
    this.active = opener && !opener.isClosed() ? opener : open[open.length - 1] ?? this.active;
  }

  private resetDialogSignal(): void {
    this.dialogOpened = new Promise((resolve) => {
      this.dialogWake = () => resolve(DIALOG);
    });
  }

  private race<T>(p: Promise<T>): Promise<Raced<T>> {
    if (this.held) {
      p.catch(() => {});
      return Promise.resolve(DIALOG);
    }
    return Promise.race([p, this.dialogOpened]);
  }

  // ---- observe ----------------------------------------------------------

  async observe(opts: { screenshot?: boolean; sensitive?: boolean; settle?: SettleResult; popup?: boolean }): Promise<Observation> {
    const meta = { settled: opts.settle?.settled ?? true, settle_ms: opts.settle?.ms ?? 0, popup_followed: opts.popup || undefined };
    if (this.held) return this.dialogObservation({ tabs: await this.listTabs(), ...meta });

    // The three reads are independent, so they go out together: Steel's CDP
    // endpoint adds about 200ms to every message whatever the distance, and
    // sent one after another they cost three of those.
    const page = this.active;
    const [tabs, vp, raw] = await Promise.all([
      this.listTabs(),
      this.race(page.evaluate(readViewport)),
      this.race(page.ariaSnapshotJSON({ mode: "ai", boxes: true, timeout: this.limits.snapshotMs }) as Promise<unknown>),
    ]);
    const base = { tabs, ...meta };
    if (vp === DIALOG || raw === DIALOG) return this.dialogObservation(base);
    this.viewports.set(page, vp);

    const nodes = (Array.isArray(raw) ? raw : [raw]) as Array<AriaNode | string>;
    const refs = index(nodes);
    toPageSpace(nodes);
    const scoped = scope(nodes, vp.height);
    if (opts.sensitive) redactEditable(scoped.nodes);
    const { tree, truncated } = render(scoped.nodes, this.limits.treeChars);
    this.live = { id: `s${++this.seq}`, page, refs };

    let screenshot: string | undefined;
    if (opts.screenshot && !opts.sensitive) {
      const png = await this.race(page.screenshot({ type: "png", timeout: this.limits.snapshotMs }));
      if (png !== DIALOG) screenshot = png.toString("base64");
    }
    return {
      ...base,
      snapshot_id: this.live.id,
      url: page.url(),
      title: vp.title,
      tree,
      tree_hash: treeHash(scoped.nodes),
      scroll_y: vp.scrollY,
      omitted: scoped.omitted,
      truncated,
      screenshot,
    };
  }

  // frame takes the picture a replay keeps: the viewport as a JPEG, with every
  // field browserd marked before a Vault fill painted over by Playwright, on
  // top of the in-page masking the live view already shows. Values found by
  // pattern are hidden by that in-page layer only. It never waits out a
  // dialog: the page is paused and the picture would be of nothing new.
  async frame(): Promise<FrameResult> {
    if (this.held) throw new WireError(Code.dialogOpen, 409, "a dialog is open");
    const page = this.active;
    const vp = await this.race(page.evaluate(readViewport));
    if (vp === DIALOG) throw new WireError(Code.dialogOpen, 409, "a dialog is open");
    const jpeg = await this.race(
      page.screenshot({
        type: "jpeg",
        quality: frameQuality,
        mask: [hiddenLocator(page)],
        maskColor: "#d6d6d4",
        animations: "disabled",
        caret: "hide",
        timeout: this.limits.snapshotMs,
      }),
    );
    if (jpeg === DIALOG) throw new WireError(Code.dialogOpen, 409, "a dialog is open");
    return { image: jpeg.toString("base64"), width: vp.width, height: vp.height, url: page.url(), title: vp.title };
  }

  private dialogObservation(base: { tabs: Tab[]; settled: boolean; settle_ms: number; popup_followed?: boolean }): Observation {
    const h = this.held!;
    const dialog: DialogView = { type: h.dialog.type(), message: h.dialog.message().slice(0, 2000), tab_id: this.tabs.get(h.page) ?? "", act_id: h.actId };
    return { ...base, snapshot_id: "", url: h.page.url(), title: "", tree: "", tree_hash: "", scroll_y: 0, omitted: 0, truncated: false, dialog };
  }

  private listTabs(): Promise<Tab[]> {
    const open = this.context.pages().filter((p) => !p.isClosed());
    return Promise.all(
      open.map(async (p) => ({ tab_id: this.tabs.get(p) ?? "", title: await this.titleOf(p), url: p.url(), active: p === this.active })),
    );
  }

  private async titleOf(p: Page): Promise<string> {
    if (this.held?.page === p) return "";
    const t = await this.race(p.title().catch(() => ""));
    return t === DIALOG ? "" : t.slice(0, 300);
  }

  // ---- describe ---------------------------------------------------------

  private requireLive(snapshotID: string): Live {
    if (!this.live || this.live.id !== snapshotID || this.live.page !== this.active || this.live.page.isClosed()) {
      throw new WireError(Code.staleSnapshot, 409, "snapshot is not the live one; observe again");
    }
    return this.live;
  }

  async describe(snapshotID: string, ref: string): Promise<ElementInfo> {
    if (this.held) throw new WireError(Code.dialogOpen, 409, "a dialog is open");
    const live = this.requireLive(snapshotID);
    const entry = live.refs.get(ref);
    if (!entry) throw new WireError(Code.unknownRef, 404, `ref ${ref} is not in snapshot ${snapshotID}`);
    const info = await this.describeRef(live.page, ref, entry);
    if (!info) throw new WireError(Code.targetGone, 409, `ref ${ref} is no longer attached`);
    return info;
  }

  // describeRef resolves a ref and reads its facts. $eval neither waits for
  // the element nor holds a handle open across calls, so it takes about four
  // round trips where Locator.evaluate takes six or seven; on Steel each costs
  // about 200ms, so it still gets the action budget. A ref names at most one
  // element, which is all $eval needs. A timeout is reported as one: calling
  // it "gone" sent the model hunting for an element that was there.
  private async describeRef(page: Page, ref: string, entry: RefEntry): Promise<ElementInfo | null> {
    let slow = false;
    const facts = await this.race(
      within(page.$eval(`aria-ref=${ref}`, describeElement), this.limits.actionMs).catch((e) => {
        slow = isTimeout(e);
        return null;
      }),
    );
    if (facts === DIALOG) throw new WireError(Code.dialogOpen, 409, "a dialog opened");
    if (slow) throw new WireError(Code.timeout, 504, `ref ${ref} did not answer in ${this.limits.actionMs}ms`);
    if (!facts) return null;
    return { ref, role: entry.role, name: entry.name, ...facts };
  }

  // verify proves the ref still names the element the guard classified. It
  // re-derives role and name with Playwright's role engine rather than taking
  // a snapshot, because any snapshot call rebuilds the ref table. Top-page
  // refs take one round trip; frame refs need the element's own frame.
  private async verify(page: Page, ref: string, expect: Expect): Promise<boolean> {
    const role = expect.role as Parameters<Page["getByRole"]>[0];
    if (frameOf(ref) === "") {
      if (originOf(page.url()) !== expect.frame_origin) return false;
      const both = page.locator(`aria-ref=${ref}`).and(page.getByRole(role, { name: expect.name, exact: true }));
      return (await both.count().catch(() => 0)) === 1;
    }
    let h: ElementHandle | null = null;
    const cands: ElementHandle[] = [];
    try {
      h = await page.locator(`aria-ref=${ref}`).elementHandle({ timeout: this.limits.actionMs });
      if (!h) return false;
      const frame = await h.ownerFrame();
      if (!frame) return false;
      cands.push(...(await frame.getByRole(role, { name: expect.name, exact: true }).elementHandles()));
      const [same, origin] = await h.evaluate((el, cs) => [cs.includes(el), String(location.origin)] as const, cands);
      return same && origin === expect.frame_origin;
    } catch {
      return false;
    } finally {
      for (const c of cands) void c.dispose().catch(() => {});
      if (h) void h.dispose().catch(() => {});
    }
  }

  // rematch looks for the one element a harmless re-render put in the
  // target's place. It dispatches nothing; the runtime re-classifies the
  // candidate and decides whether to send the act again.
  private async rematch(expect: Expect, sensitive: boolean): Promise<ActResult> {
    const observation = await this.observe({ sensitive });
    const live = this.live;
    if (!live) return { outcome: "not_applied", error_code: Code.targetChanged, observation };
    const matches: ElementInfo[] = [];
    for (const [ref, entry] of live.refs) {
      if (entry.role !== expect.role || !sameName(entry.name, expect.name)) continue;
      const info = await this.describeRef(live.page, ref, entry);
      if (info && info.frame_origin === expect.frame_origin) matches.push(info);
      if (matches.length > 1) break;
    }
    const candidate = matches.length === 1 ? { snapshot_id: live.id, element: matches[0]! } : undefined;
    return { outcome: "not_applied", error_code: Code.targetChanged, message: candidate ? "target re-rendered" : "target changed", candidate, observation };
  }

  // ---- act --------------------------------------------------------------

  async act(snapshotID: string, a: Action, opts: { sensitive?: boolean }): Promise<ActResult> {
    const phases = new Phases();
    const r = await this.actTimed(snapshotID, a, !!opts.sensitive, phases);
    return { ...r, phases_ms: phases.done() };
  }

  private async actTimed(snapshotID: string, a: Action, sensitive: boolean, phases: Phases): Promise<ActResult> {
    if (a.kind === "dialog") return this.answerDialog(a, sensitive);
    if (this.held) {
      return { outcome: "not_applied", error_code: Code.dialogOpen, message: "answer the open dialog first", observation: await this.observe({ sensitive }) };
    }

    let loc: Locator | undefined;
    if (a.ref) {
      if (!a.expect) throw new WireError(Code.badRequest, 400, "a ref act needs expect");
      if (!this.live || this.live.id !== snapshotID || this.live.page !== this.active) {
        // The ref's snapshot is gone (the page moved on, or the session was
        // reopened). Nothing is dispatched; the one element matching the
        // digest, if any, comes back as a candidate for the runtime to judge.
        return this.rematch(a.expect, sensitive);
      }
      const ok = await this.verify(this.active, a.ref, a.expect);
      phases.mark("verify");
      if (!ok) return this.rematch(a.expect, sensitive);
      loc = this.active.locator(`aria-ref=${a.ref}`);
    } else if (["click", "double_click", "type", "select"].includes(a.kind)) {
      throw new WireError(Code.badRequest, 400, `${a.kind} needs a ref`);
    }

    // Pre-dispatch checks: failures here are definite. Nothing reached the
    // page, so the step settles not_applied rather than indeterminate.
    const pre = await this.precheck(a, loc);
    phases.mark("precheck");
    if (pre) return { outcome: "not_applied", error_code: Code.notActionable, message: pre, observation: await this.observe({ sensitive }) };

    return this.dispatch(a, sensitive, () => this.perform(a, loc), phases);
  }

  // protectedFill writes a broker-materialized value into a verified field.
  // No rematch: a re-rendered target goes back through authorization. The
  // value never appears in an error, a log, or the returned observation.
  async protectedFill(snapshotID: string, ref: string, expect: Expect, value: string): Promise<ActResult> {
    if (this.held) return { outcome: "not_applied", error_code: Code.dialogOpen, observation: await this.observe({ sensitive: true }) };
    if (!this.live || this.live.id !== snapshotID || this.live.page !== this.active) {
      return { outcome: "not_applied", error_code: Code.staleSnapshot, observation: await this.observe({ sensitive: true }) };
    }
    if (!(await this.verify(this.active, ref, expect))) {
      return { outcome: "not_applied", error_code: Code.targetChanged, observation: await this.observe({ sensitive: true }) };
    }
    const loc = this.active.locator(`aria-ref=${ref}`);
    const pre = await this.precheck({ kind: "type", ref }, loc);
    if (pre) return { outcome: "not_applied", error_code: Code.notActionable, message: pre, observation: await this.observe({ sensitive: true }) };
    return this.dispatch({ kind: "type", ref }, true, async () => {
      // Hidden first: the field must never draw a character of the value.
      await markHidden(loc, this.limits.actionMs);
      await loc.fill(value, { timeout: this.limits.actionMs });
    });
  }

  private async precheck(a: Action, loc: Locator | undefined): Promise<string | null> {
    try {
      switch (a.kind) {
        case "click":
        case "double_click":
          // trial runs every actionability check, including that the element
          // itself receives the pointer event, without clicking.
          await loc!.click({ trial: true, timeout: this.limits.actionMs });
          return null;
        case "type":
        case "select": {
          // One round trip for all three, not three in a row. Each is
          // bounded: verify just found the element, but one that leaves
          // meanwhile must not hold the act for Playwright's default 30s.
          const t = this.limits.actionMs;
          const [visible, enabled, editable] = await Promise.all([
            loc!.isVisible(),
            loc!.isEnabled({ timeout: t }),
            a.kind === "type" ? loc!.isEditable({ timeout: t }) : true,
          ]);
          if (!visible) return "the element is not visible";
          if (!enabled) return "the element is disabled";
          if (!editable) return "the element is not editable";
          return null;
        }
        case "navigate":
          return /^https?:\/\//i.test(a.url ?? "") ? null : "navigate needs an http(s) URL";
        case "switch_tab":
          return this.pageByTab(a.tab_id) ? null : `no tab ${a.tab_id}`;
        default:
          return null;
      }
    } catch (e) {
      return firstLine(e);
    }
  }

  private async perform(a: Action, loc: Locator | undefined): Promise<void> {
    const t = this.limits.actionMs;
    const page = this.active;
    if (a.kind !== "scroll") this.centred.delete(page);
    switch (a.kind) {
      case "click":
        return loc!.click({ timeout: t });
      case "double_click":
        return loc!.dblclick({ timeout: t });
      case "type":
        await loc!.fill(a.text ?? "", { timeout: t });
        if (a.submit) await loc!.press("Enter", { timeout: t });
        return;
      case "select":
        await loc!.selectOption(a.values ?? [], { timeout: t });
        return;
      case "press": {
        const chord = chordOf(a.keys ?? []);
        return loc ? loc.press(chord, { timeout: t }) : page.keyboard.press(chord);
      }
      case "scroll": {
        // The viewport comes from the observation the model just read, and
        // the pointer moves to the centre only when something else moved it:
        // each skipped call is a Steel round trip on most steps of a long read.
        const vp = this.viewports.get(page) ?? (await page.evaluate(readViewport));
        const dist = Math.round((a.amount ?? 0.8) * (a.direction === "left" || a.direction === "right" ? vp.width : vp.height));
        const dx = a.direction === "left" ? -dist : a.direction === "right" ? dist : 0;
        const dy = a.direction === "up" ? -dist : a.direction === "down" || !a.direction ? dist : 0;
        if (loc) return loc.evaluate((el, [x, y]) => el.scrollBy(x!, y!), [dx, dy]);
        if (!this.centred.has(page)) {
          await page.mouse.move(vp.width / 2, vp.height / 2);
          this.centred.add(page);
        }
        return page.mouse.wheel(dx, dy);
      }
      case "navigate":
        await page.goto(a.url!, { waitUntil: "domcontentloaded", timeout: this.limits.navigationMs });
        return;
      case "back":
        await page.goBack({ waitUntil: "domcontentloaded", timeout: this.limits.navigationMs });
        return;
      case "switch_tab": {
        const p = this.pageByTab(a.tab_id)!;
        this.active = p;
        await p.bringToFront();
        return;
      }
      case "wait":
        if (a.wait_text) {
          await page.getByText(a.wait_text).first().waitFor({ timeout: Math.min(a.ms ?? 5000, 15000) }).catch(() => {});
        } else {
          await page.waitForTimeout(Math.min(a.ms ?? 1000, 10000));
        }
        return;
      default:
        throw new WireError(Code.badRequest, 400, `unknown act kind ${a.kind}`);
    }
  }

  // dispatch runs the act, raced against a dialog. A dialog opening mid-act
  // means the act reached the page: Playwright's promise would stay pending
  // until its timeout, which must not be misread as an ambiguous outcome.
  private async dispatch(a: Action, sensitive: boolean, run: () => Promise<void>, phases = new Phases()): Promise<ActResult> {
    this.inFlightAct = a.act_id ?? "";
    this.acting = true;
    this.openedDuringAct = undefined;
    try {
      try {
        const r = await this.race(run().then(() => "done" as const));
        phases.mark("dispatch");
        if (r === DIALOG) return { outcome: "applied", observation: await this.observe({ sensitive }) };
      } catch (e) {
        if (e instanceof WireError) throw e;
        const msg = firstLine(e);
        const nav = /net::ERR_/.test(msg);
        return {
          outcome: nav ? "not_applied" : "indeterminate",
          error_code: nav ? Code.navigationFailed : Code.timeout,
          message: sensitive ? "the act did not complete" : msg,
          observation: await this.observe({ sensitive }).catch(() => undefined),
        };
      }
      // Settle before looking for a popup: Chrome reports a tab the act opened
      // only after the click itself resolves, and settling covers that gap
      // without a fixed sleep on every step.
      let settle = await this.settle();
      const opened = this.openedDuringAct as Page | undefined;
      let popup = false;
      if (opened && !opened.isClosed() && opened !== this.active) {
        this.active = opened;
        popup = true;
        settle = await this.settle();
      }
      phases.mark("settle");
      const observation = await this.observe({ sensitive, settle, popup });
      phases.mark("observe");
      return { outcome: "applied", observation };
    } finally {
      this.inFlightAct = "";
      this.acting = false;
    }
  }

  private async settle(): Promise<SettleResult> {
    const page = this.active;
    const started = Date.now();
    for (let attempt = 0; attempt < 2; attempt++) {
      try {
        await this.race(page.waitForLoadState("domcontentloaded", { timeout: this.limits.navigationMs }));
        const r = await this.race(page.evaluate(settleDOM, { quietMs: this.limits.settleQuietMs, capMs: this.limits.settleCapMs }));
        if (r === DIALOG) return { settled: true, ms: Date.now() - started };
        return { settled: r.settled, ms: Date.now() - started };
      } catch {
        // A navigation destroyed the context mid-wait; wait for the new
        // document once, then report unsettled rather than loop.
      }
    }
    return { settled: false, ms: Date.now() - started };
  }

  private async answerDialog(a: Action, sensitive: boolean): Promise<ActResult> {
    const h = this.held;
    if (!h) return { outcome: "not_applied", error_code: Code.noDialog, observation: await this.observe({ sensitive }) };
    try {
      if (a.dialog?.action === "accept") await h.dialog.accept(a.dialog.text);
      else await h.dialog.dismiss();
    } catch (e) {
      return { outcome: "indeterminate", error_code: Code.timeout, message: firstLine(e), observation: await this.observe({ sensitive }).catch(() => undefined) };
    }
    this.held = undefined;
    this.resetDialogSignal();
    this.active = h.page.isClosed() ? this.active : h.page;
    const settle = await this.settle();
    return { outcome: "applied", observation: await this.observe({ sensitive, settle }) };
  }

  // keepAlive sends a browser-level CDP command: it reaches the vendor as
  // activity and works while a dialog has the page paused, which a page-level
  // call would not.
  async keepAlive(): Promise<void> {
    const cdp = await this.browser.newBrowserCDPSession();
    try {
      await cdp.send("Browser.getVersion");
    } finally {
      await cdp.detach().catch(() => {});
    }
  }

  async readText(snapshotID: string | undefined, ref: string | undefined, sensitive: boolean): Promise<string> {
    if (sensitive) throw new WireError(Code.badRequest, 400, "page text is withheld after a protected fill");
    if (this.held) throw new WireError(Code.dialogOpen, 409, "a dialog is open");
    const page = this.active;
    let r: Raced<string>;
    if (ref) {
      this.requireLive(snapshotID ?? "");
      // innerText runs in Playwright's own world in one round trip; an
      // evaluate in the page's world takes six or seven on Steel. The text
      // is clipped here rather than in the page, which costs only transfer.
      r = await this.race(page.locator(`aria-ref=${ref}`).innerText({ timeout: this.limits.actionMs }).then((t) => clipText(t, this.limits.textChars)));
    } else {
      r = await this.race(page.evaluate(readPageText, this.limits.textChars));
    }
    if (r === DIALOG) throw new WireError(Code.dialogOpen, 409, "a dialog opened");
    return r;
  }

  private pageByTab(tab?: string): Page | undefined {
    return this.context.pages().find((p) => !p.isClosed() && this.tabs.get(p) === tab);
  }
}

// Phases records elapsed time between marks.
class Phases {
  private last = Date.now();
  private readonly out: Record<string, number> = {};
  mark(name: string): void {
    const now = Date.now();
    this.out[name] = now - this.last;
    this.last = now;
  }
  done(): Record<string, number> {
    return this.out;
  }
}

const KEY_NAMES: Record<string, string> = {
  ctrl: "Control", control: "Control", cmd: "Meta", meta: "Meta", command: "Meta", alt: "Alt", option: "Alt",
  shift: "Shift", enter: "Enter", return: "Enter", esc: "Escape", escape: "Escape", tab: "Tab", space: " ",
  backspace: "Backspace", delete: "Delete", up: "ArrowUp", down: "ArrowDown", left: "ArrowLeft", right: "ArrowRight",
  pageup: "PageUp", pagedown: "PageDown", home: "Home", end: "End",
};

export function chordOf(keys: string[]): string {
  return keys
    .map((k) => KEY_NAMES[k.toLowerCase()] ?? (k.length === 1 ? k : k[0]!.toUpperCase() + k.slice(1)))
    .join("+");
}

// originOf matches location.origin in the page: "null" for opaque origins.
function originOf(url: string): string {
  try {
    const o = new URL(url).origin;
    return o === "null" ? "null" : o;
  } catch {
    return "null";
  }
}

// redact strips credentials from text that may quote a vendor endpoint.
export function redact(text: string): string {
  return text.replace(/(api[_-]?key|token|apiKey)=[^&\s"']+/gi, "$1=REDACTED");
}

function firstLine(e: unknown): string {
  return String((e as Error)?.message ?? e).split("\n")[0]!.slice(0, 300);
}

// isTimeout reports Playwright's timeout, which it signals by error name.
function isTimeout(e: unknown): boolean {
  return (e as Error | undefined)?.name === "TimeoutError";
}

// within bounds a Playwright call that takes no timeout of its own, failing
// the way Playwright's own timeouts do. The call itself runs on; only reads
// are bounded this way.
function within<T>(p: Promise<T>, ms: number): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  const late = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      const e = new Error(`timed out after ${ms}ms`);
      e.name = "TimeoutError";
      reject(e);
    }, ms);
  });
  p.catch(() => {});
  return Promise.race([p, late]).finally(() => clearTimeout(timer));
}
