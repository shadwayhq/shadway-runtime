// Package recipe is the pure model of a custom action or automation: a typed
// graph of nodes a builder assembles (by chat or on the canvas), the small
// spreadsheet-style expression language its mappings are written in, the
// validation that decides whether a graph may be published, and the graph hash
// a published revision pins.
//
// Nothing here performs I/O. The runtime that walks a published graph lives in
// recipebind; the connectors it calls sit behind the Registry port declared in
// connector.go. Keeping the model pure means the same validation runs in the
// builder, at publish, and before every firing, and always agrees with itself.
//
// Three rules shape the package:
//
//   - A graph is data, never code. Expressions reference upstream node outputs,
//     do arithmetic, compare, and call a closed set of functions. There is no
//     loop, no assignment, no host access, and evaluation is bounded, so a
//     mapping can never run away or reach outside the firing.
//   - Every write is judged. A node that changes the outside world must say how
//     a retry is made safe (its idempotency strategy), carry an answered policy
//     (run or ask), and be checked by a Verify node, or the graph does not
//     publish.
//   - Problems are for people. Validation reports each problem in plain
//     language against the node it concerns, because the builder shows them to
//     someone who has never seen a stack trace.
package recipe
