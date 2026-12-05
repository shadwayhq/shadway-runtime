//go:build dbos_recovery

// This test proves the property the entire architecture rests on: a task
// survives the process that started it dying. It is a real crash — a child
// process starts a durable workflow, lets it complete its first step, then
// exits with os.Exit (no cleanup, no shutdown) while the workflow is parked in a
// durable sleep. A second process then launches on the same database and must
// carry that workflow to completion WITHOUT re-running the already-completed
// step.
//
// It is a cross-process test with real timing, so it is gated behind the
// `dbos_recovery` build tag and excluded from the default `go test`. Run it
// explicitly:
//
//	go test -tags dbos_recovery -run TestCrashRecovery ./scheduler/
//
// By default it runs against an ephemeral SQLite system database. To prove the
// SAME property on the production engine — Postgres — point it at an isolated
// DBOS system database using a least-privilege test role:
//
//	DBOS_RECOVERY_DATABASE_URL="$DBOS_SYSTEM_DATABASE_URL" \
//	  go test -tags dbos_recovery -run TestCrashRecovery ./scheduler/
//
// Each run uses a unique app name and workflow ID (a nonce shared parent→child),
// so successive runs never collide on the persistent Postgres system tables.
package scheduler_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	_ "github.com/dbos-inc/dbos-transact-golang/dbos/driver/sqlite"

	"github.com/shadwayhq/shadway-runtime/scheduler"
)

const (
	// roleEnv selects which half of the test a process runs. Empty = the parent
	// verifier; "crasher" = the child that starts the workflow and dies.
	roleEnv = "DBOS_RECOVERY_ROLE"
	// dirEnv carries the shared working directory (database + signal files) from
	// parent to child.
	dirEnv = "DBOS_RECOVERY_DIR"

	// pgURLEnv, when set, points the test at a Postgres system database instead of
	// the default ephemeral SQLite file — the same URL in both processes.
	pgURLEnv = "DBOS_RECOVERY_DATABASE_URL"

	// nonceEnv carries a per-run nonce from parent to child so both processes agree
	// on the app name and workflow ID. It keeps runs isolated on a persistent
	// Postgres system DB, where a fixed ID would let a stale run's rows leak in.
	nonceEnv = "DBOS_RECOVERY_NONCE"

	// A fixed executor ID shared by both processes. DBOS resumes a workflow only
	// on a process whose executor ID matches the one that started it, so recovery
	// across a "crash" requires pinning it. DBOS reads it from DBOS__VMID.
	executorEnv = "DBOS__VMID"
	executorID  = "recovery-test-executor"

	recoverWorkflowID = "recover-me"
	crashSleep        = 5 * time.Second  // the durable wait the crash interrupts
	recoverDeadline   = 30 * time.Second // how long the verifier waits for completion
)

// recoveryInput carries the signal-file paths into the workflow. It is the
// workflow's input, so DBOS persists it and replays it verbatim on recovery —
// the recovering process needs no out-of-band knowledge of these paths.
type recoveryInput struct {
	MarkerFile string // appended to by the "mark" step — the exactly-once probe
	ReadyFile  string // written by the "ready" step — see below
	DoneFile   string // written by the final step, only reachable after recovery
}

// recoveryWorkflow is deliberately staged so the crash can be timed against a
// durable checkpoint rather than a wall clock:
//
//	mark  -> append one line to MarkerFile        (the effect we count)
//	ready -> create ReadyFile                      (checkpoint barrier, see below)
//	sleep -> durable sleep (the crash lands here)
//	done  -> create DoneFile                       (only after recovery)
//
// The ready step is the crux of the non-flaky proof. DBOS records each step's
// result before the next step begins, so by the time `ready` runs, `mark` is
// already durably checkpointed. The child waits for ReadyFile before crashing;
// its existence therefore GUARANTEES `mark` was checkpointed, which guarantees
// recovery replays `mark`'s recorded result instead of re-running it. Hence
// MarkerFile must contain exactly one line no matter when within the sleep the
// crash occurred — no timing grace required.
func recoveryWorkflow(ctx dbos.Context, in recoveryInput) (string, error) {
	if _, err := dbos.RunAsStep(ctx, func(context.Context) (string, error) {
		return "", appendLine(in.MarkerFile, "mark")
	}); err != nil {
		return "", err
	}
	if _, err := dbos.RunAsStep(ctx, func(context.Context) (string, error) {
		return "", os.WriteFile(in.ReadyFile, []byte("ready"), 0o600)
	}); err != nil {
		return "", err
	}
	if _, err := dbos.Sleep(ctx, crashSleep); err != nil {
		return "", err
	}
	if _, err := dbos.RunAsStep(ctx, func(context.Context) (string, error) {
		return "", os.WriteFile(in.DoneFile, []byte("done"), 0o600)
	}); err != nil {
		return "", err
	}
	return "completed", nil
}

func TestCrashRecovery(t *testing.T) {
	if os.Getenv(roleEnv) == "crasher" {
		runCrasher(t)
		return // unreachable: runCrasher calls os.Exit.
	}
	runVerifier(t)
}

// runCrasher starts the workflow, waits until it has provably checkpointed its
// first step, then hard-exits to simulate a crash mid-task. It runs in the child
// process.
func runCrasher(t *testing.T) {
	dir := os.Getenv(dirEnv)
	in := inputFor(dir)

	rt := mustLaunch(t, dir)
	// No defer rt.Stop(): the whole point is to die without a clean shutdown.

	if _, err := dbos.RunWorkflow(rt.DBOS(), recoveryWorkflow, in,
		dbos.WithWorkflowID(workflowID())); err != nil {
		t.Fatalf("crasher: start workflow: %v", err)
	}

	// Wait for the durable checkpoint barrier, then crash while the workflow is
	// parked in its durable sleep.
	if !waitForFile(in.ReadyFile, crashSleep) {
		t.Fatalf("crasher: workflow did not reach ready barrier in time")
	}
	os.Exit(1)
}

// runVerifier spawns the crasher, waits for it to die, then launches a fresh
// runtime on the same database and asserts the workflow is recovered to
// completion exactly once. It runs in the parent process.
func runVerifier(t *testing.T) {
	dir := t.TempDir()
	in := inputFor(dir)

	// A per-run nonce, shared with the child, isolates this run's workflow rows on
	// a persistent Postgres system DB. The verifier is ordinary test code (not a
	// workflow body), so using the wall clock here is fine.
	nonce := strconv.FormatInt(time.Now().UnixNano(), 10)
	os.Setenv(nonceEnv, nonce)

	// 1. Spawn the crasher as a child running only this test.
	child := exec.Command(os.Args[0], "-test.run=^TestCrashRecovery$", "-test.v")
	child.Env = append(os.Environ(),
		roleEnv+"=crasher",
		dirEnv+"="+dir,
		executorEnv+"="+executorID,
		nonceEnv+"="+nonce,
	)
	child.Stdout, child.Stderr = os.Stdout, os.Stderr

	if err := child.Run(); err == nil {
		t.Fatal("crasher exited 0; expected a non-zero exit from os.Exit(1)")
	}

	// Sanity: the crasher must have gotten far enough to checkpoint step one.
	if !fileExists(in.ReadyFile) {
		t.Fatal("crasher died before the ready barrier; test cannot prove recovery")
	}
	if fileExists(in.DoneFile) {
		t.Fatal("workflow completed in the crasher; there was nothing to recover")
	}

	// 2. Recover: a brand-new runtime on the same database, same executor ID.
	os.Setenv(executorEnv, executorID)
	rt := mustLaunch(t, dir)
	defer func() {
		if err := rt.Stop(); err != nil {
			t.Errorf("verifier: Stop: %v", err)
		}
	}()

	// 3. Launch triggers recovery asynchronously; wait for the workflow to finish
	// the step it could only reach after being resumed.
	if !waitForFile(in.DoneFile, recoverDeadline) {
		t.Fatalf("workflow was not recovered to completion within %s", recoverDeadline)
	}

	// 4. Exactly-once: the recovered run must NOT have re-executed step one.
	lines := countLines(t, in.MarkerFile)
	if lines != 1 {
		t.Fatalf("mark step ran %d times across the crash; want exactly 1 (recovery must replay, not re-run)", lines)
	}
}

// --- helpers -----------------------------------------------------------------

func inputFor(dir string) recoveryInput {
	return recoveryInput{
		MarkerFile: filepath.Join(dir, "marker"),
		ReadyFile:  filepath.Join(dir, "ready"),
		DoneFile:   filepath.Join(dir, "done"),
	}
}

// mustLaunch builds and starts a runtime on the shared system database — SQLite
// by default, Postgres when pgURLEnv is set. Both the crasher and the verifier use
// identical config (same app name, version, executor ID, and database) so recovery
// matches; the nonce-derived app name is what keeps that config identical across
// the two processes while isolating this run from others.
func mustLaunch(t *testing.T, dir string) *scheduler.Runtime {
	t.Helper()
	rt, err := scheduler.New(context.Background(), scheduler.Config{
		AppName:           appName(),
		AppVersion:        "v1",
		SystemDatabaseURL: systemDBURL(dir),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	dbos.RegisterWorkflow(rt.DBOS(), recoveryWorkflow)
	if err := rt.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return rt
}

// systemDBURL selects the DBOS system database: a Postgres URL from the
// environment when provided, otherwise an ephemeral SQLite file under dir. Both
// processes resolve to the same value — the Postgres URL rides through the child's
// inherited environment; the SQLite path is the shared temp dir.
func systemDBURL(dir string) string {
	if u := os.Getenv(pgURLEnv); u != "" {
		return u
	}
	return "sqlite:" + filepath.Join(dir, "dbos.sqlite")
}

// appName and workflowID fold in the shared nonce so each run's workflows are
// namespaced independently — required on a persistent Postgres system DB, inert
// on the per-run SQLite file.
func appName() string    { return "recovery-test-" + os.Getenv(nonceEnv) }
func workflowID() string { return recoverWorkflowID + "-" + os.Getenv(nonceEnv) }

func appendLine(path, text string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(text + "\n"); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// waitForFile polls for a file's existence up to timeout. Polling (rather than a
// filesystem watcher) keeps the cross-process signaling simple and dependency-free.
func waitForFile(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fileExists(path) {
			return true
		}
		time.Sleep(15 * time.Millisecond)
	}
	return false
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return len(strings.Split(strings.TrimSpace(string(b)), "\n"))
}
