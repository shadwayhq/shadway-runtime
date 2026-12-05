// Functions evaluated inside the page. They run in the page's main world, so
// page scripts could in principle shadow the builtins they use; the guard's
// load-bearing evidence (role and accessible name) comes from Playwright's own
// injected engine instead, and these only add form and link context.

export interface DescribeFacts {
  type: string;
  href: string;
  nearby: string;
  in_form: boolean;
  method: string;
  action: string;
  submits: boolean;
  editable: boolean;
  visible: boolean;
  frame_origin: string;
}

// describeElement ports steel/inspect.go's inspectScript from a point lookup
// to the resolved element itself.
export const describeElement = (el: Element): DescribeFacts => {
  const h = el as HTMLElement & HTMLInputElement;
  const tag = el.tagName.toLowerCase();
  const type = (el.getAttribute("type") || "").toLowerCase();
  const clip = (s: unknown) => String(s || "").replace(/\s+/g, " ").trim().slice(0, 200);
  const form = (h.form as HTMLFormElement | null) || el.closest("form");
  const submits =
    !!form &&
    ((tag === "button" && (type === "" || type === "submit")) ||
      (tag === "input" && (type === "submit" || type === "image")));
  const nonText = ["button", "submit", "reset", "image", "checkbox", "radio", "file", "hidden", "range", "color"];
  const editable =
    h.isContentEditable ||
    (tag === "textarea" && !h.readOnly && !h.disabled) ||
    (tag === "input" && !nonText.includes(type) && !h.readOnly && !h.disabled) ||
    (tag === "select" && !h.disabled);
  const link = el.closest("a[href]") as HTMLAnchorElement | null;
  // Playwright's own visibility rule: a non-empty box and not visibility:hidden.
  const r = el.getBoundingClientRect();
  const visible = r.width > 0 && r.height > 0 && getComputedStyle(el).visibility !== "hidden";
  return {
    type,
    href: link ? String(link.href || "") : "",
    nearby: clip(el.parentElement && (el.parentElement as HTMLElement).innerText),
    in_form: !!form,
    method: form ? (form.getAttribute("method") || "get").toLowerCase() : "",
    action: form ? String(form.action || "") : "",
    submits,
    editable,
    visible,
    frame_origin: String(location.origin),
  };
};

export interface SettleResult {
  settled: boolean;
  ms: number;
}

// settleDOM resolves once the main content has gone quietMs without a
// mutation, or at capMs. Asides, frames, and live regions are ignored: a
// ticker or ad rotation never goes quiet and would pin every step at the cap.
export const settleDOM = ({ quietMs, capMs }: { quietMs: number; capMs: number }): Promise<SettleResult> => {
  const root = document.querySelector("main,[role=main]") || document.body;
  if (!root) return Promise.resolve({ settled: true, ms: 0 });
  const noisy =
    "aside,[role=complementary],iframe,marquee,[aria-live],[role=timer],[role=marquee],[role=status],[role=log],[role=progressbar]";
  const ignored = (n: Node) => {
    const e = n.nodeType === 1 ? (n as Element) : n.parentElement;
    return !!(e && e.closest(noisy));
  };
  const start = performance.now();
  return new Promise((resolve) => {
    let last = start;
    const mo = new MutationObserver((recs) => {
      if (recs.some((r) => !ignored(r.target))) last = performance.now();
    });
    mo.observe(root, { subtree: true, childList: true, attributes: true, characterData: true });
    const tick = () => {
      const now = performance.now();
      if (now - last >= quietMs || now - start >= capMs) {
        mo.disconnect();
        resolve({ settled: now - last >= quietMs, ms: Math.round(now - start) });
      } else setTimeout(tick, 50);
    };
    setTimeout(tick, 50);
  });
};

export interface Viewport {
  width: number;
  height: number;
  scrollY: number;
  title: string;
}

// readViewport also reads the title, saving a round trip per observation:
// the browser is remote, so every call costs network latency.
export const readViewport = (): Viewport => ({
  width: window.innerWidth,
  height: window.innerHeight,
  scrollY: Math.round(window.scrollY || 0),
  title: String(document.title || "").slice(0, 300),
});

// clipText mirrors steel/inspect.go's pageScript: innerText already skips
// hidden elements and script bodies; runs of blank lines are folded.
export const clipText = (text: string, max: number): string => text.replace(/\n{3,}/g, "\n\n").slice(0, max);

export const readPageText = (max: number): string =>
  String(document.body?.innerText || "")
    .replace(/\n{3,}/g, "\n\n")
    .slice(0, max);
