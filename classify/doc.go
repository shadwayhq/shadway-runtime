// Package classify decides whether a proposed step runs on its own, asks a
// person first, or is blocked, from facts code can verify and judgments a model
// can only add to.
//
// Everything here is pure and replay-safe: the parsers read typed values out of
// strings, the card gathers an action's declared facts, and the decision table
// maps a card to Run, Ask, or Block with one plain-language reason. No function
// in this package calls a model; a caller asks its [shadway.Judge] outside any
// durable workflow body and hands the recorded [shadway.Judgment] in.
//
// The invariant: a judgment can only raise risk. Every rule starts from the
// verdict the declared facts alone imply and may move it toward Ask, never
// toward Run. A missing, failed, or unsure judgment therefore costs a question
// to a person, never an unchecked effect, and the gateway still disposes.
package classify
