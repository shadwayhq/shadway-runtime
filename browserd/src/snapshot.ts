import { createHash } from "node:crypto";

// AriaNode is one node of page.ariaSnapshotJSON({mode: "ai", boxes: true}).
// Playwright adds state flags (checked, level, cursor, active, ...) as extra
// keys, so the type stays open.
export interface AriaNode {
  role: string;
  name?: string;
  ref?: string;
  box?: Box;
  text?: string;
  url?: string;
  children?: Array<AriaNode | string>;
  [flag: string]: unknown;
}

export interface Box {
  x: number;
  y: number;
  width: number;
  height: number;
}

// Keys that are structure, not state, and never rendered as [flag=value].
const STRUCTURAL = new Set(["role", "name", "ref", "box", "text", "url", "children"]);

// Flags that change when the pointer or focus moves. They are rendered for the
// model but excluded from the hash: focus moving is not the page progressing.
const VOLATILE = new Set(["active", "focused", "cursor", "hover"]);

// Roles whose content updates on its own. Their text is excluded from the hash,
// or a ticker would make every step look like progress and hide a stall.
const LIVE_ROLES = new Set(["timer", "marquee", "log", "status", "progressbar"]);

const INTERACTIVE = new Set([
  "button", "link", "textbox", "searchbox", "checkbox", "radio", "combobox",
  "listbox", "option", "menuitem", "menuitemcheckbox", "menuitemradio", "tab",
  "switch", "slider", "spinbutton", "treeitem",
]);

const EDITABLE = new Set(["textbox", "searchbox", "combobox", "spinbutton"]);

// toPageSpace rewrites every box inside an iframe into top-page viewport
// coordinates. Playwright measures a frame's descendants from the frame's own
// origin, so without this a card field in a payment iframe would look
// off-screen and be scoped out.
export function toPageSpace(nodes: Array<AriaNode | string>, dx = 0, dy = 0): void {
  for (const n of nodes) {
    if (typeof n === "string") continue;
    if (n.box && (dx || dy)) n.box = { ...n.box, x: n.box.x + dx, y: n.box.y + dy };
    if (!n.children) continue;
    if (n.role === "iframe" && n.box) toPageSpace(n.children, n.box.x, n.box.y);
    else toPageSpace(n.children, dx, dy);
  }
}

export interface Scoped {
  nodes: Array<AriaNode | string>;
  omitted: number;
}

// scope keeps nodes whose box meets the band from one viewport above to one
// below the visible area, plus their ancestors. A node without a box inherits
// its parent's verdict. Text children of a tall container are kept only when
// the container fits in the band, since their own position is unknown.
export function scope(nodes: Array<AriaNode | string>, viewportHeight: number): Scoped {
  const top = -viewportHeight;
  const bottom = 2 * viewportHeight;
  let omitted = 0;
  const meets = (b: Box) => b.y + b.height >= top && b.y <= bottom;

  const walk = (n: AriaNode | string, parentIn: boolean, parentFits: boolean): AriaNode | string | null => {
    if (typeof n === "string") return parentIn && parentFits ? n : null;
    const self = n.box ? meets(n.box) : parentIn;
    const fits = n.box ? n.box.height <= bottom - top : parentFits;
    const kids: Array<AriaNode | string> = [];
    for (const c of n.children ?? []) {
      const k = walk(c, self, fits);
      if (k !== null) kids.push(k);
    }
    if (!self && kids.length === 0) {
      omitted += countInteractive(n);
      return null;
    }
    if (!self && n.box) {
      // An off-band container kept only for its on-band descendants still
      // counts its dropped interactive children.
      omitted += countInteractive(n) - countInteractiveList(kids);
    }
    return { ...n, children: n.children ? kids : undefined };
  };

  const out: Array<AriaNode | string> = [];
  for (const n of nodes) {
    const k = walk(n, true, true);
    if (k !== null) out.push(k);
  }
  return { nodes: out, omitted: Math.max(0, omitted) };
}

function countInteractive(n: AriaNode): number {
  return (INTERACTIVE.has(n.role) ? 1 : 0) + countInteractiveList(n.children ?? []);
}

function countInteractiveList(list: Array<AriaNode | string>): number {
  let c = 0;
  for (const k of list) if (typeof k !== "string") c += countInteractive(k);
  return c;
}

// redactEditable blanks the value of every editable control. A run that has
// handled a protected value never shows the model any field contents, so a
// leak through an echoed field cannot reach the reasoner or the audit trail.
export function redactEditable(nodes: Array<AriaNode | string>): void {
  for (const n of nodes) {
    if (typeof n === "string") continue;
    if (EDITABLE.has(n.role) && n.text !== undefined) n.text = "[redacted]";
    if (EDITABLE.has(n.role) && n.children) n.children = n.children.filter((c) => typeof c !== "string");
    if (n.children) redactEditable(n.children);
  }
}

// render prints the tree in Playwright MCP's compact format, which models are
// already fluent in: - button "Place order" [ref=e14].
export function render(nodes: Array<AriaNode | string>, maxChars: number): { tree: string; truncated: boolean } {
  const lines: string[] = [];
  let size = 0;
  let truncated = false;
  const quote = (s: string) => JSON.stringify(s);
  const walk = (n: AriaNode | string, depth: number) => {
    if (truncated) return;
    const pad = "  ".repeat(depth);
    let line: string;
    if (typeof n === "string") {
      line = `${pad}- text: ${quote(n)}`;
    } else {
      let head = `${pad}- ${n.role}`;
      if (n.name) head += ` ${quote(n.name)}`;
      for (const [k, v] of Object.entries(n)) {
        if (STRUCTURAL.has(k) || k === "cursor" || v === undefined || v === false) continue;
        head += v === true ? ` [${k}]` : ` [${k}=${v}]`;
      }
      if (n.ref) head += ` [ref=${n.ref}]`;
      if (n.text !== undefined) head += `: ${quote(n.text)}`;
      line = head;
    }
    if (size + line.length + 1 > maxChars) {
      truncated = true;
      return;
    }
    lines.push(line);
    size += line.length + 1;
    if (typeof n === "string") return;
    if (n.url) {
      const u = `${pad}  - /url: ${n.url}`;
      lines.push(u);
      size += u.length + 1;
    }
    for (const c of n.children ?? []) walk(c, depth + 1);
  };
  for (const n of nodes) walk(n, 0);
  return { tree: lines.join("\n"), truncated };
}

// Landmarks whose free text is chrome around the content: tickers, ads,
// clocks. Their controls' names still count (a header "Cart (1)" link is real
// progress), but their loose text does not.
const PERIPHERAL = new Set(["complementary", "banner", "contentinfo"]);

// treeHash fingerprints the page for the progress governor. Refs and boxes are
// dropped (scrolling and re-renders change them without changing the page),
// as are volatile focus flags, live-region content, and loose text in
// peripheral landmarks: a ticker would otherwise make every step look like
// progress and hide a stall.
export function treeHash(nodes: Array<AriaNode | string>): string {
  const canon = (n: AriaNode | string, quiet: boolean): unknown => {
    if (typeof n === "string") return quiet ? "" : n;
    const q = quiet || PERIPHERAL.has(n.role) || LIVE_ROLES.has(n.role);
    const out: Record<string, unknown> = {};
    for (const k of Object.keys(n).sort()) {
      if (k === "ref" || k === "box" || k === "children" || VOLATILE.has(k)) continue;
      if (k === "text" && q && !INTERACTIVE.has(n.role)) continue;
      out[k] = n[k];
    }
    if (n.children && !LIVE_ROLES.has(n.role)) out.children = n.children.map((c) => canon(c, q));
    return out;
  };
  return createHash("sha256").update(JSON.stringify(nodes.map((n) => canon(n, false)))).digest("hex");
}

export interface RefEntry {
  role: string;
  name: string;
}

// index maps every ref in the full (unscoped) snapshot to its role and name.
// The model may only act on refs it was shown, but rematching and describe
// need the whole page.
export function index(nodes: Array<AriaNode | string>, into = new Map<string, RefEntry>()): Map<string, RefEntry> {
  for (const n of nodes) {
    if (typeof n === "string") continue;
    if (n.ref) into.set(n.ref, { role: n.role, name: n.name ?? "" });
    if (n.children) index(n.children, into);
  }
  return into;
}

// frameOf returns a ref's frame prefix: "" for the top page, "f1" for f1e3.
export function frameOf(ref: string): string {
  const m = /^(f\d+)e\d+$/.exec(ref);
  return m?.[1] ?? "";
}

// sameName compares accessible names the way the runtime compares the model's
// copy of a name: whitespace collapsed, case ignored.
export function sameName(a: string, b: string): boolean {
  const norm = (s: string) => s.replace(/\s+/g, " ").trim().toLowerCase();
  return norm(a) === norm(b);
}
