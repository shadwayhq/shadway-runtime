// Wire types shared by the HTTP layer and the Go client in
// providers/browser/internal/browserd. Field names are snake_case because the
// Go side decodes them with encoding/json tags; keep both in step.

export type Outcome = "applied" | "not_applied" | "indeterminate";

export interface Expect {
  role: string;
  name: string;
  frame_origin: string;
}

export interface Tab {
  tab_id: string;
  title: string;
  url: string;
  active: boolean;
}

export interface DialogView {
  type: string;
  message: string;
  tab_id: string;
  // act_id names the act that was in flight when the dialog opened, so the
  // runtime can run an accept under the approval that act already holds.
  act_id: string;
}

export interface Observation {
  // snapshot_id is empty while a dialog is open: the page's JavaScript is
  // paused, so no snapshot can be taken and every earlier ref is stale.
  snapshot_id: string;
  url: string;
  title: string;
  tabs: Tab[];
  tree: string;
  tree_hash: string;
  scroll_y: number;
  omitted: number;
  truncated: boolean;
  dialog?: DialogView;
  popup_followed?: boolean;
  screenshot?: string;
  settled: boolean;
  settle_ms: number;
}

export interface ElementInfo {
  ref: string;
  role: string;
  name: string;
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

export type ActKind =
  | "click"
  | "double_click"
  | "type"
  | "select"
  | "press"
  | "scroll"
  | "navigate"
  | "back"
  | "switch_tab"
  | "dialog"
  | "wait";

export interface Action {
  kind: ActKind;
  act_id?: string;
  ref?: string;
  expect?: Expect;
  text?: string;
  submit?: boolean;
  keys?: string[];
  url?: string;
  values?: string[];
  tab_id?: string;
  dialog?: { action: "accept" | "dismiss"; text?: string };
  direction?: "up" | "down" | "left" | "right";
  amount?: number;
  wait_text?: string;
  ms?: number;
}

export interface Candidate {
  snapshot_id: string;
  element: ElementInfo;
}

export interface ActResult {
  outcome: Outcome;
  // phases_ms attributes the act's wall time (verify, precheck, dispatch,
  // settle, observe) so evals can see where latency goes.
  phases_ms?: Record<string, number>;
  error_code?: string;
  message?: string;
  candidate?: Candidate;
  observation?: Observation;
}

// FrameResult is one replay frame: a base64 JPEG of the viewport, masked.
// url and title are web content: untrusted.
export interface FrameResult {
  image: string;
  width: number;
  height: number;
  url: string;
  title: string;
}

// Error codes. A code on a not_applied result guarantees nothing reached the
// page; the runtime may re-observe and let the model decide again.
export const Code = {
  staleSnapshot: "stale_snapshot",
  targetChanged: "target_changed",
  targetGone: "target_gone",
  unknownRef: "unknown_ref",
  notActionable: "not_actionable",
  dialogOpen: "dialog_open",
  noDialog: "no_dialog",
  unknownTab: "unknown_tab",
  badRequest: "bad_request",
  sessionUnknown: "session_unknown",
  leaseMismatch: "lease_mismatch",
  unauthorized: "unauthorized",
  timeout: "timeout",
  attachFailed: "attach_failed",
  navigationFailed: "navigation_failed",
} as const;

export class WireError extends Error {
  readonly code: string;
  readonly status: number;
  constructor(code: string, status: number, message: string) {
    super(message);
    this.code = code;
    this.status = status;
  }
}
