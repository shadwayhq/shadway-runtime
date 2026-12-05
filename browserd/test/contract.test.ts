// Contract tests for browserd against a real local Chrome over CDP, the same
// path production takes to Steel. Each test pins one guarantee the runtime's
// commit barrier relies on.
import assert from "node:assert/strict";
import { after, before, describe, test } from "node:test";
import { chromium, type Page } from "playwright-core";
import { Client, refOf, start, target, type Harness } from "./harness.ts";

let h: Harness;
let c: Client;

before(async () => {
  h = await start();
  c = new Client(h, "main");
  assert.equal((await c.attach()).status, 200);
});

after(async () => {
  await h.close();
});

describe("observe and act on refs", () => {
  test("observe returns refs, tabs, and a hash", async () => {
    const o = (await c.goto(`${h.originA}/form.html`)).observation;
    assert.match(o.tree, /textbox "Email" \[ref=e\d+\]/);
    assert.match(o.tree, /button "Continue" \[ref=e\d+\]/);
    assert.equal(o.tabs.filter((t: any) => t.active).length, 1);
    assert.match(o.tree_hash, /^[0-9a-f]{64}$/);
    assert.ok(o.snapshot_id);
  });

  test("describe reports form evidence from the element itself", async () => {
    const o = (await c.goto(`${h.originA}/form.html`)).observation;
    const el = await c.describe(o.snapshot_id, refOf(o.tree, "button", "Continue"));
    assert.equal(el.role, "button");
    assert.equal(el.submits, true);
    assert.equal(el.method, "post");
    assert.equal(el.frame_origin, h.originA);
  });

  test("a verified click lands on the element the guard saw", async () => {
    const o = (await c.goto(`${h.originA}/duplicate-names.html`)).observation;
    // Two buttons share the name "Delete"; the ref pins the first.
    const t = await target(c, o.snapshot_id, refOf(o.tree, "button", "Delete", 0));
    const r = await c.act(o.snapshot_id, { kind: "click", ...t });
    assert.equal(r.outcome, "applied");
    assert.match(await c.text(), /log: delete-draft$/m);
  });

  test("an expect that no longer matches refuses without clicking", async () => {
    const o = (await c.goto(`${h.originA}/form.html`)).observation;
    const ref = refOf(o.tree, "button", "Continue");
    const r = await c.act(o.snapshot_id, { kind: "click", ref, expect: { role: "button", name: "Place order", frame_origin: h.originA } });
    assert.equal(r.outcome, "not_applied");
    assert.equal(r.error_code, "target_changed");
    assert.doesNotMatch(await c.text(), /log:/);
  });

  test("a stale snapshot re-finds the element as a candidate, without clicking", async () => {
    const o1 = (await c.goto(`${h.originA}/form.html`)).observation;
    const t = await target(c, o1.snapshot_id, refOf(o1.tree, "button", "Continue"));
    await c.observe();
    const r = await c.act(o1.snapshot_id, { kind: "click", ...t });
    assert.equal(r.outcome, "not_applied");
    assert.equal(r.error_code, "target_changed");
    assert.equal(r.candidate.element.name, "Continue");
    assert.doesNotMatch(await c.text(), /log:/);
  });

  test("an act with no snapshot at all re-finds the element (resume after approval)", async () => {
    const o = (await c.goto(`${h.originA}/form.html`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "button", "Continue"));
    const r = await c.act("", { kind: "click", ...t });
    assert.equal(r.error_code, "target_changed");
    assert.ok(r.candidate);
    const done = await c.act(r.candidate.snapshot_id, { kind: "click", ref: r.candidate.element.ref, expect: t.expect });
    assert.equal(done.outcome, "applied");
  });

  test("the pinned playwright-core resolves aria-ref inside iframes", async () => {
    const o = (await c.goto(`${h.originA}/checkout.html?frame=${encodeURIComponent(h.originB + "/card.html")}`)).observation;
    const ref = refOf(o.tree, "textbox", "Card number");
    assert.match(ref, /^f\d+e\d+$/);
    const el = await c.describe(o.snapshot_id, ref);
    assert.equal(el.frame_origin, h.originB);
    assert.equal(el.editable, true);
  });
});

describe("misclick traps", () => {
  test("a layout shift cannot redirect a ref click", async () => {
    const o = (await c.goto(`${h.originA}/layout-shift.html`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "button", "Place order"));
    await new Promise((r) => setTimeout(r, 400)); // the trap button moves in
    const r = await c.act(o.snapshot_id, { kind: "click", ...t });
    assert.equal(r.outcome, "applied");
    const log = await c.text();
    assert.match(log, /place-order/);
    assert.doesNotMatch(log, /trap/);
  });

  test("an overlay covering the target is not_actionable, and nothing is clicked", async () => {
    const o = (await c.goto(`${h.originA}/overlay.html`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "button", "Add to cart"));
    const fast = new Client(h, "main");
    const r = await fast.act(o.snapshot_id, { kind: "click", ...t });
    assert.equal(r.outcome, "not_applied");
    assert.equal(r.error_code, "not_actionable");
    assert.doesNotMatch(await c.text(), /log:/);
  });

  test("a re-rendered button comes back as exactly one candidate", async () => {
    const o = (await c.goto(`${h.originA}/rerender.html`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "button", "Continue"));
    await new Promise((r) => setTimeout(r, 500)); // at least one re-render
    const r = await c.act(o.snapshot_id, { kind: "click", ...t });
    assert.equal(r.outcome, "not_applied");
    assert.equal(r.error_code, "target_changed");
    assert.ok(r.candidate, "expected a candidate");
    assert.equal(r.candidate.element.name, "Continue");
    assert.doesNotMatch(await c.text(), /log:/);
  });

  test("same-named buttons give no candidate after a mismatch", async () => {
    const o = (await c.goto(`${h.originA}/duplicate-names.html`)).observation;
    const ref = refOf(o.tree, "button", "Delete", 0);
    const r = await c.act(o.snapshot_id, { kind: "click", ref, expect: { role: "button", name: "Delete", frame_origin: "http://elsewhere" } });
    assert.equal(r.outcome, "not_applied");
    assert.equal(r.candidate, undefined);
  });
});

describe("dialogs", () => {
  test("a click that opens confirm() returns applied with the dialog, promptly", async () => {
    const o = (await c.goto(`${h.originA}/confirm.html`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "button", "Pay $40"));
    const started = Date.now();
    const r = await c.act(o.snapshot_id, { kind: "click", act_id: "effect-7", ...t });
    const ms = Date.now() - started;
    assert.equal(r.outcome, "applied");
    assert.equal(r.observation.dialog.type, "confirm");
    assert.equal(r.observation.dialog.message, "Confirm payment of $40?");
    assert.equal(r.observation.dialog.act_id, "effect-7");
    assert.equal(r.observation.snapshot_id, "");
    assert.ok(ms < 1500, `took ${ms}ms`);

    // While it is open, observe answers without hanging and other acts are refused.
    const t0 = Date.now();
    const o2 = await c.observe();
    assert.ok(Date.now() - t0 < 1000);
    assert.equal(o2.dialog.type, "confirm");
    const blocked = await c.act("", { kind: "navigate", url: `${h.originA}/form.html` });
    assert.equal(blocked.error_code, "dialog_open");

    // A held dialog pauses the page; keepalive still reaches the browser.
    const ka = await h.call("main", "keepalive", { lease: c.lease });
    assert.equal(ka.status, 200);

    const acc = await c.act("", { kind: "dialog", dialog: { action: "accept" } });
    assert.equal(acc.outcome, "applied");
    assert.equal(acc.observation.dialog, undefined);
    assert.match(await c.text(), /log: paid/);
  });

  test("a dismissed confirm is declined, not silently accepted", async () => {
    const o = (await c.goto(`${h.originA}/confirm.html`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "button", "Pay $40"));
    await c.act(o.snapshot_id, { kind: "click", ...t });
    await c.act("", { kind: "dialog", dialog: { action: "dismiss" } });
    assert.match(await c.text(), /log: declined/);
  });
});

describe("tabs", () => {
  test("a target=_blank link follows the new tab, and switch_tab returns", async () => {
    const o = (await c.goto(`${h.originA}/newtab.html`)).observation;
    const opener = o.tabs.find((t: any) => t.active).tab_id;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "link", "Open docs"));
    const r = await c.act(o.snapshot_id, { kind: "click", ...t });
    assert.equal(r.observation.popup_followed, true);
    assert.match(r.observation.url, /page2\.html$/);
    assert.match(r.observation.tree, /heading "Documentation"/);
    const back = await c.act(r.observation.snapshot_id, { kind: "switch_tab", tab_id: opener });
    assert.match(back.observation.url, /newtab\.html$/);
  });

  test("closing a popup returns to its opener", async () => {
    const o = (await c.goto(`${h.originA}/newtab.html`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "button", "Sign in"));
    const r = await c.act(o.snapshot_id, { kind: "click", ...t });
    assert.match(r.observation.url, /signin\.html$/);
    const t2 = await target(c, r.observation.snapshot_id, refOf(r.observation.tree, "button", "Continue"));
    const done = await c.act(r.observation.snapshot_id, { kind: "click", ...t2 });
    assert.match(done.observation.url, /newtab\.html$/);
    assert.match(await c.text(), /log: signed-in/);
  });
});

describe("settle, hash, and scoping", () => {
  test("a live ticker neither pins settle at the cap nor changes the hash", async () => {
    const o = (await c.goto(`${h.originA}/ticker.html`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "button", "Show balance"));
    const r = await c.act(o.snapshot_id, { kind: "click", ...t });
    assert.equal(r.observation.settled, true);
    assert.ok(r.observation.settle_ms < 1500, `settle took ${r.observation.settle_ms}ms`);
    const a = await c.observe();
    await new Promise((res) => setTimeout(res, 300));
    const b = await c.observe();
    assert.equal(a.tree_hash, b.tree_hash);
  });

  test("moving focus does not change the hash", async () => {
    const o = (await c.goto(`${h.originA}/ticker.html`)).observation;
    const r = await c.act(o.snapshot_id, { kind: "press", keys: ["Tab"] });
    const r2 = await c.act(r.observation.snapshot_id, { kind: "press", keys: ["Tab"] });
    assert.equal(r.observation.tree_hash, r2.observation.tree_hash);
  });

  test("off-screen nodes are scoped out, and read_text still returns their text", async () => {
    const o = (await c.goto(`${h.originA}/long.html`)).observation;
    assert.match(o.tree, /button "Top action"/);
    assert.doesNotMatch(o.tree, /Bottom action/);
    assert.ok(o.omitted >= 1);
    assert.match(await c.text(), /refund window is 30 days/);
  });

  test("read_text on a ref returns that element's text alone", async () => {
    const o = (await c.goto(`${h.originA}/long.html`)).observation;
    const ref = refOf(o.tree, "heading", "Terms");
    const r = await h.call("main", "read_text", { lease: c.lease, snapshot_id: o.snapshot_id, ref });
    assert.equal(r.status, 200);
    assert.equal(r.body.text, "Terms");
  });

  test("a second scroll moves the page as far again without re-placing the pointer", async () => {
    const o = (await c.goto(`${h.originA}/long.html`)).observation;
    const one = await c.act(o.snapshot_id, { kind: "scroll", direction: "down", amount: 0.5 });
    const two = await c.act(one.observation.snapshot_id, { kind: "scroll", direction: "down", amount: 0.5 });
    assert.ok(one.observation.scroll_y > 0, `first scroll left scroll_y at ${one.observation.scroll_y}`);
    assert.equal(two.observation.scroll_y, 2 * one.observation.scroll_y);
  });

  test("card fields inside an on-screen iframe stay in the scoped snapshot", async () => {
    const o = (await c.goto(`${h.originA}/checkout.html?frame=${encodeURIComponent(h.originB + "/card.html")}`)).observation;
    assert.match(o.tree, /textbox "Card number" \[ref=f\d+e\d+\]/);
  });
});

describe("protected fill", () => {
  test("fills a cross-origin iframe field and never logs or echoes the value", async () => {
    const o = (await c.goto(`${h.originA}/checkout.html?frame=${encodeURIComponent(h.originB + "/card.html")}`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "textbox", "Card number"));
    const secret = "4242424242424242";
    const r = await h.call("main", "protected_fill", { lease: c.lease, snapshot_id: o.snapshot_id, ...t, value: secret });
    assert.equal(r.status, 200);
    assert.equal(r.body.outcome, "applied");
    assert.doesNotMatch(JSON.stringify(r.body), new RegExp(secret));
    assert.match(r.body.observation.tree, /\[redacted\]/);
    assert.doesNotMatch(h.logs.join("\n"), new RegExp(secret));
  });
});

describe("masking", () => {
  // A second CDP client sees the page as the live view does: whatever the
  // rendered DOM shows is what a person watching would see.
  async function pageAt(url: string): Promise<Page> {
    const b = await chromium.connectOverCDP(h.cdpURL);
    const p = b.contexts()[0]!.pages().find((pg) => pg.url().startsWith(url));
    assert.ok(p, `no page at ${url}`);
    return p;
  }
  const highlighted = (p: Page) =>
    p.evaluate(() => {
      const hl = (CSS as unknown as { highlights: Map<string, Iterable<Range>> }).highlights.get("shadway-hidden");
      return hl ? Array.from(hl, (r) => r.toString()) : [];
    });

  test("a protected fill hides its field before the value lands", async () => {
    const o = (await c.goto(`${h.originA}/checkout.html?frame=${encodeURIComponent(h.originB + "/card.html")}`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "textbox", "Card number"));
    const r = await h.call("main", "protected_fill", { lease: c.lease, snapshot_id: o.snapshot_id, ...t, value: "4242424242424242" });
    assert.equal(r.body.outcome, "applied");
    const p = await pageAt(`${h.originA}/checkout.html`);
    const field = p.frameLocator("iframe").locator("input[name=cardnumber]");
    assert.equal(await field.getAttribute("data-shadway-hidden"), "vault");
    const color = await field.evaluate((el) => getComputedStyle(el).color);
    assert.equal(color, "rgba(0, 0, 0, 0)");
  });

  test("a frame is a JPEG of the page, taken after a protected fill without failing", async () => {
    const o = (await c.goto(`${h.originA}/checkout.html?frame=${encodeURIComponent(h.originB + "/card.html")}`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "textbox", "Card number"));
    await h.call("main", "protected_fill", { lease: c.lease, snapshot_id: o.snapshot_id, ...t, value: "4242424242424242" });
    const r = await h.call("main", "frame", { lease: c.lease });
    assert.equal(r.status, 200);
    const img = Buffer.from(r.body.image, "base64");
    assert.deepEqual([...img.subarray(0, 3)], [0xff, 0xd8, 0xff], "JPEG magic");
    assert.ok(r.body.width > 0 && r.body.height > 0);
    assert.match(r.body.url, /checkout\.html/);
  });

  test("Social Security and card numbers on a page are hidden; order numbers are not", async () => {
    await c.goto(`${h.originA}/review.html`);
    const p = await pageAt(`${h.originA}/review.html`);
    await p.waitForFunction(() => (CSS as unknown as { highlights: Map<string, unknown> }).highlights.has("shadway-hidden"));
    const hidden = await highlighted(p);
    assert.deepEqual(hidden.sort(), ["123-45-6789", "4242 4242 4242 4242"]);
    assert.equal(await p.locator("#taxid").getAttribute("data-shadway-hidden"), "pattern");
    assert.equal(await p.locator("#notes").getAttribute("data-shadway-hidden"), null);
  });

  test("a number the page shows later is hidden as it appears", async () => {
    const o = (await c.goto(`${h.originA}/review.html`)).observation;
    const t = await target(c, o.snapshot_id, refOf(o.tree, "button", "Add"));
    await c.act(o.snapshot_id, { kind: "click", ...t });
    const p = await pageAt(`${h.originA}/review.html`);
    await p.waitForFunction(() => {
      const hl = (CSS as unknown as { highlights: Map<string, Iterable<Range>> }).highlights.get("shadway-hidden");
      return !!hl && Array.from(hl, (r) => r.toString()).includes("987-65-4321");
    });
  });
});

describe("slow pages", () => {
  // Over a remote browser a describe takes most of a second. One that runs out
  // of time must say so: reporting it as gone sent the model looking for an
  // element that was there all along.
  test("a describe that runs out of time is a timeout, not a missing element", async () => {
    const slow = await start({ actionMs: 1 });
    try {
      const sc = new Client(slow, "slow");
      assert.equal((await sc.attach()).status, 200);
      const o = (await sc.goto(`${slow.originA}/form.html`)).observation;
      const ref = /\[ref=(e\d+)\]/.exec(o.tree)![1]!;
      const r = await slow.call("slow", "describe", { lease: sc.lease, snapshot_id: o.snapshot_id, ref });
      assert.equal(r.status, 504);
      assert.equal(r.body.error.code, "timeout");
    } finally {
      await slow.close();
    }
  });
});

describe("leases and idle", () => {
  test("a new lease supersedes the old holder", async () => {
    const other = new Client(h, "leased", "lease-a");
    await other.attach();
    const next = new Client(h, "leased", "lease-b");
    await next.attach();
    const r = await h.call("leased", "observe", { lease: "lease-a" });
    assert.equal(r.status, 409);
    assert.equal(r.body.error.code, "lease_mismatch");
    assert.equal((await h.call("leased", "detach", { lease: "lease-b" })).body.ok, true);
  });

  test("an idle connection is dropped", async () => {
    const h2 = await start({}, 400);
    try {
      const s = new Client(h2, "idle");
      await s.attach();
      await new Promise((r) => setTimeout(r, 900));
      const r = await h2.call("idle", "observe", { lease: s.lease });
      assert.equal(r.status, 404);
      assert.equal(r.body.error.code, "session_unknown");
    } finally {
      await h2.close();
    }
  });
});

describe("attach failures", () => {
  test("an unreachable endpoint fails with a redacted call log", async () => {
    const r = await h.call("bad", "attach", { lease: "l", cdp_url: "ws://127.0.0.1:1/devtools/browser/x?apiKey=supersecret123" });
    assert.equal(r.status, 502);
    assert.equal(r.body.error.code, "attach_failed");
    assert.doesNotMatch(JSON.stringify(r.body), /supersecret123/);
    assert.doesNotMatch(h.logs.join("\n"), /supersecret123/);
  });
});
