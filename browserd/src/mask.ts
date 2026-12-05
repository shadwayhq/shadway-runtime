import type { BrowserContext, Locator, Page } from "playwright-core";

// Masking keeps private values off every screen a person sees: the live view,
// the vendor's own recording, and the replay frames Shadway stores. It works on
// the rendered page itself rather than on pictures of it, because the live view
// is the vendor's video of the real screen and there is no later step at which
// a frame could be painted over.
//
// Two kinds of value are hidden. Vault values are marked by browserd before it
// fills them, so a field is hidden before its first character is drawn. Values
// a page shows on its own (a Social Security or card number on a review page,
// or typed from paperwork) are found by pattern. Text is hidden with the CSS
// Custom Highlight API, which styles ranges without touching the page's DOM, so
// a framework that owns those nodes never sees a foreign element appear.
//
// The script runs in the page's main world, where page scripts could undo it.
// It is a display layer, not the security boundary: the model never sees these
// values either way, and stored frames are additionally masked by Playwright
// from the marked boxes when they are captured.

export const HIDDEN_ATTR = "data-shadway-hidden";

// maskInit installs the stylesheet and the pattern watcher in one document.
// It is idempotent, so re-running it on attach or before a fill is harmless.
// Everything it needs is defined inside it: it is serialized into the page.
export const maskInit = (attr: string): void => {
  const w = window as unknown as { __shadwayMask?: boolean };
  if (w.__shadwayMask) return;
  w.__shadwayMask = true;

  // Hatched grey, the "Hidden" look the product uses for Vault values. The
  // text and caret go transparent; a password field's own dots go too, so a
  // field never reveals the value's length either.
  const css =
    `[${attr}]{color:transparent!important;-webkit-text-fill-color:transparent!important;` +
    `text-shadow:none!important;caret-color:transparent!important;-webkit-text-security:none!important;` +
    `background-image:repeating-linear-gradient(135deg,#d6d6d4 0 3px,#ececea 3px 7px)!important}` +
    `::highlight(shadway-hidden){color:transparent;background-color:#d6d6d4}`;
  const addStyle = () => {
    if (document.getElementById("__shadway_mask")) return;
    const s = document.createElement("style");
    s.id = "__shadway_mask";
    s.textContent = css;
    (document.head || document.documentElement).appendChild(s);
  };

  // A dashed or spaced US Social Security number, or a 13 to 19 digit card
  // number that passes the Luhn check. Bare nine-digit runs are left alone:
  // too many order and tracking numbers look like them.
  const ssn = /\b\d{3}[- ]\d{2}[- ]\d{4}\b/g;
  const card = /\b(?:\d[ -]?){12,18}\d\b/g;
  const luhn = (s: string): boolean => {
    const d = s.replace(/\D/g, "");
    let sum = 0;
    for (let i = 0; i < d.length; i++) {
      let n = d.charCodeAt(d.length - 1 - i) - 48;
      if (i % 2 === 1) {
        n *= 2;
        if (n > 9) n -= 9;
      }
      sum += n;
    }
    return d.length >= 13 && sum % 10 === 0;
  };
  const sensitive = (text: string): Array<[number, number]> => {
    const out: Array<[number, number]> = [];
    for (const m of text.matchAll(ssn)) out.push([m.index!, m.index! + m[0].length]);
    for (const m of text.matchAll(card)) if (luhn(m[0])) out.push([m.index!, m.index! + m[0].length]);
    return out;
  };
  // Fields whose purpose alone makes them private, whatever is typed.
  const privateField = (el: HTMLInputElement): boolean => {
    const ac = (el.getAttribute("autocomplete") || "").toLowerCase();
    if (ac.startsWith("cc-number") || ac.startsWith("cc-csc")) return true;
    const key = `${el.name} ${el.id} ${el.getAttribute("aria-label") || ""}`.toLowerCase();
    return /\b(ssn|social.?security|tax.?id|taxpayer|itin|routing|account.?number|card.?number|cvc|cvv)\b/.test(key);
  };

  const highlights = (CSS as unknown as { highlights?: Map<string, unknown> }).highlights;
  const Hl = (window as unknown as { Highlight?: new (...r: Range[]) => unknown }).Highlight;
  const scan = () => {
    addStyle();
    for (const el of Array.from(document.querySelectorAll("input,textarea")) as HTMLInputElement[]) {
      if (el.hasAttribute(attr)) continue;
      if (el.type === "hidden") continue;
      if (privateField(el) || sensitive(el.value).length > 0) el.setAttribute(attr, "pattern");
    }
    if (!highlights || !Hl || !document.body) return;
    const ranges: Range[] = [];
    const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
    for (let n = walker.nextNode(); n; n = walker.nextNode()) {
      const text = n.nodeValue || "";
      if (text.length < 9 || !/\d/.test(text)) continue;
      for (const [a, b] of sensitive(text)) {
        const r = document.createRange();
        r.setStart(n, a);
        r.setEnd(n, b);
        ranges.push(r);
      }
    }
    highlights.set("shadway-hidden", new Hl(...ranges));
  };

  // One scan per animation frame at most, however busy the page is.
  let queued = false;
  const queue = () => {
    if (queued) return;
    queued = true;
    requestAnimationFrame(() => {
      queued = false;
      scan();
    });
  };
  const begin = () => {
    scan();
    new MutationObserver(queue).observe(document.documentElement, { subtree: true, childList: true, characterData: true });
    document.addEventListener("input", queue, true);
  };
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", begin, { once: true });
  else begin();
  addStyle();
};

// installMask arms masking for every document the session will load and for
// the ones already open, in every frame.
export async function installMask(context: BrowserContext): Promise<void> {
  await context.addInitScript(maskInit, HIDDEN_ATTR);
  await Promise.all(context.pages().map((p) => maskPage(p)));
}

export async function maskPage(page: Page): Promise<void> {
  await Promise.all(page.frames().map((f) => f.evaluate(maskInit, HIDDEN_ATTR).catch(() => {})));
}

// markHidden hides a field before a Vault value is written into it. It runs in
// the field's own frame, so a cross-origin card iframe gets its stylesheet too.
export async function markHidden(loc: Locator, timeoutMs: number): Promise<void> {
  const el = await loc.elementHandle({ timeout: timeoutMs });
  try {
    const frame = await el.ownerFrame();
    await frame?.evaluate(maskInit, HIDDEN_ATTR);
    await el.evaluate((node, attr) => node.setAttribute(attr, "vault"), HIDDEN_ATTR);
  } finally {
    await el.dispose();
  }
}

// hiddenLocator is what Playwright paints over when a frame is stored.
export const hiddenLocator = (page: Page): Locator => page.locator(`[${HIDDEN_ATTR}]`);
