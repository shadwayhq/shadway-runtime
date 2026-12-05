// Package longrun is a model-in-the-loop evaluation of long-running tasks. It
// drives the real durable loop and the real model-backed planner against a
// scripted world: counterparties that reply days later, addresses that bounce,
// approvals that arrive late, deliveries that slip. Virtual time jumps whenever
// the loop parks, so a three-week collection runs in minutes.
//
// It exists to measure, not to gate: every scenario reports whether the goal
// was actually met in the world (not whether the model said so), premature
// completions, repeats of attempts that already failed, and prompt size, token,
// and cache figures per wake. Runs call a paid model, so the tests only build
// under the eval tag:
//
//	set -a; source <path to shadwayd/.env>; set +a
//	cd shadwayd/evals && GOWORK=off go test -tags eval -run TestLongRun -v -timeout 60m ./longrun
//
// EVAL_MODEL picks the planner model (default DeepSeek V4.1 Flash on
// OpenRouter). EVAL_ARMS lists compiler:guards pairs to compare (default
// "transcript:off,working_set:enforce", today's production against the new
// runtime). EVAL_SCENARIOS filters by name, EVAL_RUNS repeats each trial, and
// EVAL_OUT names a directory that receives each trial's report and final state.
// EVAL_REASONING_EFFORT, EVAL_ROUTINE_EFFORT, and EVAL_ROUTINE_MODEL set the
// planner's full-turn effort and its routine-turn effort and model, the same
// knobs as SHADWAYD_PLANNER_*.
package longrun
