// Package worker is the composition root for the durable half of shadwayd: it wires
// the runtime adapters, the model-backed planner, and the storage-backed ports into
// one agent.Agent, registers its Run as a DBOS workflow, and hands back a Starter the
// mandate service uses to begin a run. The HTTP edge and this worker have separate
// lifecycles (see config.RunMode) so a deployment can scale or isolate them apart.
//
// Capability execution is still fail-closed until hosted provider bindings are
// wired. Approval requests, lifecycle projection, planning, and durable wakes are
// fully backed by storage and DBOS.
package worker

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/retrieval"
	"github.com/shadwayhq/shadway-runtime/scheduler"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/planner"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/verifier"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// maxWakes bounds a single run's planning iterations. A job may run for months,
// waking for every reply, date and finished operation, so this is only a
// backstop; the stall governor stops a model that keeps working without moving
// the task (agent.Config.StallAskAfter).
const maxWakes = 3000

const mandateQueueName = "mandates"

// Deps are the collaborators the worker composes into the durable loop.
type Deps struct {
	Store    *storage.Store
	Signer   shadway.Signer
	Cipher   *secrets.Cipher
	Registry *modeldriver.Registry
	Clock    shadway.Clock
	Logger   *slog.Logger

	// Meter is the shared admission observability sink the wake service dumps
	// periodically. Nil-safe: a nil meter just skips the dump.
	Meter *admission.Meter

	// PolicyInvalidate drops one org and mode's cached effective policy when a
	// policy-change signal arrives, so a raised limit binds without waiting out the
	// resolver's TTL. Nil when the policy provider does not cache (the static
	// default), which leaves the signal a no-op.
	PolicyInvalidate func(orgID, mode string)

	// Executor runs authorized actions against their channels. The composition
	// root supplies the production executor (it needs the provider graph the app
	// builds); a nil Executor falls back to the fail-closed stand-in, so a
	// deployment with no providers configured still refuses honestly.
	Executor agent.Executor

	// Artifacts is the object-backed artifact store the resolver fetches into and
	// reads excerpts from. Nil when no object store is configured, which leaves
	// the two-pass resolver inert: its ports are never wired, so every wake skips
	// it and the base loop runs unchanged.
	Artifacts *artifactstore.Store

	// Sources resolves a source instance to its live adapter for the resolver's
	// retrievals. Nil defaults to an uploads-only registry, so the resolver can
	// still ground on user-provided documents where no external source is bound.
	Sources *sourcebind.Registry

	// ProtectedInventory stages each task's masked protected inventory before the
	// compile. Nil when the protected-data plane is not configured, which leaves
	// every task's inventory empty and the wake sequence unchanged.
	ProtectedInventory agent.ProtectedInventory

	// Disclosure authorizes a protected param's disclosure and is the resolver's
	// sole source of a protected reader set. Nil when the protected-data plane is
	// not configured, in which case a protected param fails closed at compile.
	Disclosure runtimeadapt.ProtectedDisclosureBroker

	// Judge answers the message questions the resolver records on outward
	// actions. Nil leaves messages to the deterministic checks alone.
	Judge shadway.Judge
}

// Worker owns the DBOS runtime and the registered agent. It is built before it is
// started so all workflows are registered before recovery resumes any in-flight run.
type Worker struct {
	rt    *scheduler.Runtime
	run   agentRun
	wake  *wakeService
	log   *slog.Logger
	queue dbos.Queue
}

// agentRun is the exact signature DBOS registers and runs — the agent's workflow.
type agentRun = func(ctx dbos.Context, taskID string) (agent.Outcome, error)

// New builds the durable loop and registers its workflow. It does NOT launch DBOS;
// call Start once the whole graph (this worker and anything else) is constructed.
func New(ctx context.Context, cfg config.Config, deps Deps) (*Worker, error) {
	toolSource := service.NewToolSource(deps.Store)
	plan, err := planner.New(deps.Registry, toolSource, planner.Config{
		ReasoningEffort:        cfg.PlannerReasoningEffort,
		RoutineReasoningEffort: cfg.PlannerRoutineReasoningEffort,
		RoutineModel:           cfg.PlannerRoutineModel,
	})
	if err != nil {
		return nil, fmt.Errorf("worker: build planner: %w", err)
	}
	// The adversarial verifier runs only when an action's assessed consequence
	// requires it. It is inert until the ActionResolver stamps consequence in
	// production, but wiring it now means the requirements layer fails closed by
	// having a verifier to call rather than treating verification as unavailable.
	verify, err := verifier.New(deps.Registry, service.NewModelSource(deps.Store), verifier.Config{})
	if err != nil {
		return nil, fmt.Errorf("worker: build verifier: %w", err)
	}

	approvalNotifier := runtimeadapt.NewApprovalNotifier(deps.Store)
	approvalInputs := runtimeadapt.NewApprovalInputs(deps.Store, deps.Cipher, deps.Clock)
	executor := deps.Executor
	if executor == nil {
		executor = deferredExecutor{}
	}

	// The two-pass evidence resolver comes online only when an artifact store is
	// configured. Its six ports are wired together or not at all: agent.New reads
	// them as a set (see agent.resolverEnabled), so a partial wiring would run the
	// resolver without a place to fetch into.
	res, err := buildResolver(deps)
	if err != nil {
		return nil, err
	}

	compiler, err := runtimeadapt.NewCompilerNamed(cfg.ContextCompiler)
	if err != nil {
		return nil, fmt.Errorf("worker: %w", err)
	}
	guards, err := guardMode(cfg.AgentGuards)
	if err != nil {
		return nil, err
	}

	ag, err := agent.New(agent.Deps{
		Planner:               plan,
		Store:                 runtimeadapt.NewStore(deps.Store, deps.Signer),
		Executor:              executor,
		Recorder:              storage.NewRecorder(deps.Store, deps.Clock),
		Notifier:              approvalNotifier,
		Clock:                 deps.Clock,
		Compiler:              compiler,
		ContextRecorder:       storage.NewContextRecorder(deps.Store),
		ActionCompiler:        runtimeadapt.NewActionResolver(deps.Store, deps.Disclosure).WithJudge(deps.Judge),
		ContinuationDeriver:   runtimeadapt.NewContinuationDeriver(),
		Asker:                 runtimeadapt.NewAsker(deps.Store),
		Operations:            operation.NewService(deps.Store),
		Verifier:              verify,
		ResearchPlanner:       res.research,
		Synthesizer:           res.synth,
		Retriever:             res.retriever,
		SourceCatalog:         res.catalog,
		EpistemicReader:       res.reader,
		EpistemicWriter:       res.writer,
		EvidenceReader:        res.evidence,
		AuthorityIssuer:       runtimeadapt.NewAuthorityIssuer(deps.Signer),
		Controller:            runtimeadapt.NewController(deps.Store),
		WakeObserver:          runtimeadapt.NewObserver(deps.Store, deps.Clock),
		ApprovalObserver:      approvalNotifier,
		EphemeralInputCleaner: approvalInputs,
		ProtectedInventory:    deps.ProtectedInventory,
	}, agent.Config{MaxWakes: maxWakes, GuardMode: guards})
	if err != nil {
		return nil, fmt.Errorf("worker: build agent: %w", err)
	}

	// DBOS would open a fixed 20-connection pool per process; size it here so a
	// rolling deploy's two processes fit the database's connection limit.
	sysPool, err := systemPool(cfg)
	if err != nil {
		return nil, err
	}
	rt, err := scheduler.New(ctx, scheduler.Config{
		AppName:           cfg.AppName,
		AppVersion:        cfg.AppVersion,
		SystemDatabaseURL: cfg.SystemDatabaseURL,
		ShutdownTimeout:   cfg.DrainTimeout,
		Logger:            deps.Logger,
		ConfigureDBOS: func(c *dbos.Config) {
			if sysPool != nil {
				c.SystemDBPool = sysPool
			}
		},
	})
	if err != nil {
		if sysPool != nil {
			sysPool.Close()
		}
		return nil, fmt.Errorf("worker: build scheduler: %w", err)
	}
	concurrency := cfg.WorkflowConcurrency
	if concurrency == 0 {
		concurrency = 100
	}
	queue, err := dbos.RegisterQueue(rt.DBOS(), mandateQueueName, dbos.WithWorkerConcurrency(concurrency))
	if err != nil {
		return nil, fmt.Errorf("worker: register mandate queue: %w", err)
	}
	// Register before Start: launching resumes in-flight workflows synchronously, so
	// every workflow the process can run must be known first.
	dbos.RegisterWorkflow(rt.DBOS(), ag.Run)

	// The wake service turns admission's fast signals into early wakes of parked
	// runs and drops a stale cached policy on a policy-change signal. The
	// invalidator is nil only when the policy provider does not cache.
	wake := newWakeService(rt, deps.Store, deps.Meter, deps.PolicyInvalidate, deps.Logger)

	return &Worker{rt: rt, run: ag.Run, wake: wake, log: deps.Logger, queue: queue}, nil
}

// resolverStack is the two-pass evidence resolver's agent ports. They are wired
// as a set: agent.resolverEnabled treats them as all-or-nothing, so the zero
// value (every port nil) leaves the resolver inert and the base loop untouched.
type resolverStack struct {
	research  agent.ResearchPlanner
	synth     agent.Synthesizer
	retriever agent.Retriever
	catalog   agent.SourceCatalog
	reader    agent.EpistemicReader
	writer    agent.EpistemicWriter
	evidence  agent.EvidenceReader
}

// buildResolver assembles the resolver's ports over the artifact store and the
// source registry. With no artifact store there is nowhere to fetch into, so it
// returns the zero stack and the resolver stays off. The registry defaults to
// uploads-only when the composition root binds no external source, which still
// lets the resolver ground assertions on user-provided documents.
func buildResolver(deps Deps) (resolverStack, error) {
	if deps.Artifacts == nil {
		return resolverStack{}, nil
	}
	sources := deps.Sources
	if sources == nil {
		sources = sourcebind.New(deps.Store)
	}
	models := service.NewModelSource(deps.Store)
	research, err := planner.NewResearchPlanner(deps.Registry, models, planner.ResolverConfig{})
	if err != nil {
		return resolverStack{}, fmt.Errorf("worker: build research planner: %w", err)
	}
	synth, err := planner.NewSynthesizer(deps.Registry, models, planner.ResolverConfig{})
	if err != nil {
		return resolverStack{}, fmt.Errorf("worker: build synthesizer: %w", err)
	}
	// Every artifact a fetch stores takes the deterministic id derived from the
	// durable operation that fetched it, so a replayed fetch dedupes onto the same
	// row instead of writing a second copy.
	ret, err := retrieval.New(retrieval.Deps{
		Sources:       sources,
		Artifacts:     deps.Artifacts,
		Clock:         deps.Clock,
		NewArtifactID: func(operationID string) string { return ids.Derived("art", operationID, 0) },
	})
	if err != nil {
		return resolverStack{}, fmt.Errorf("worker: build retriever: %w", err)
	}
	// One Epistemics backs both the reader and the writer port: the reader loads a
	// task's canonical records, the writer commits the wake's staged ones.
	epi := runtimeadapt.NewEpistemics(deps.Store, deps.Artifacts, deps.Clock.Now)
	return resolverStack{
		research:  research,
		synth:     synth,
		retriever: runtimeadapt.NewRetriever(ret, deps.Store, deps.Artifacts, deps.Clock.Now),
		catalog:   runtimeadapt.NewSourceCatalog(deps.Store),
		reader:    epi,
		writer:    epi,
		evidence:  runtimeadapt.NewEvidenceInspector(deps.Store, deps.Artifacts),
	}, nil
}

// Start launches the DBOS runtime, resuming any in-flight runs.
func (w *Worker) Start() error {
	if err := w.rt.Start(); err != nil {
		return fmt.Errorf("worker: start: %w", err)
	}
	// After Start: waking a workflow requires a launched runtime, and recovery of
	// in-flight runs has begun, so a freed pool can be signalled.
	w.wake.Start()
	w.log.Info("worker started")
	return nil
}

// Stop drains the wake service, then the DBOS runtime. The wake service goes first
// so no early wake is issued against a runtime that is shutting down.
func (w *Worker) Stop() {
	w.wake.Stop()
	if err := w.rt.Stop(); err != nil {
		w.log.Error("worker: DBOS shutdown", "err", err)
	}
}

// Starter returns the service.Starter the mandate create path uses to begin a run.
// The task id IS the DBOS workflow id, so a later wake — an approval, an event —
// reaches the correct waiting run.
func (w *Worker) Starter() service.Starter {
	return runStarter{rt: w.rt, run: w.run, queue: w.queue}
}

// ApprovalWaker returns the service port that delivers a decision to the exact
// waiting DBOS workflow with first-payload-wins idempotency.
func (w *Worker) ApprovalWaker() service.ApprovalWaker {
	return approvalWaker{rt: w.rt}
}

// IngressWaker delivers an inbound webhook event to a task's await topic. It
// adapts scheduler.Wake — whose payload-generic signature a method set cannot
// express — to the ingress.Waker port, with the provider event identity as the
// idempotency key so a redelivered webhook wakes the task at most once.
func (w *Worker) IngressWaker() ingress.Waker {
	return ingress.WakerFunc(func(taskID, topic, messageID string, sig agent.Signal) error {
		return scheduler.Wake(w.rt, taskID, topic, sig, messageID)
	})
}

type runStarter struct {
	rt    *scheduler.Runtime
	run   agentRun
	queue dbos.Queue
}

func (s runStarter) Start(_ context.Context, taskID string) error {
	if _, err := dbos.RunWorkflow(s.rt.DBOS(), s.run, taskID, dbos.WithWorkflowID(taskID), dbos.WithQueue(s.queue)); err != nil {
		return fmt.Errorf("worker: start run %s: %w", taskID, err)
	}
	return nil
}

type approvalWaker struct {
	rt *scheduler.Runtime
}

func (w approvalWaker) WakeApproval(
	_ context.Context,
	workflowID string,
	topic string,
	signal agent.Signal,
	idempotencyKey string,
) error {
	return scheduler.Wake(w.rt, workflowID, topic, signal, idempotencyKey)
}

// deferredExecutor is the fallback when no production executor is supplied — a
// deployment with no providers configured. It refuses to act, so a mandate that
// proposes a bound action fails honestly rather than silently doing nothing.
// systemPool builds the DBOS system-database pool at the configured size, with
// DBOS's own lifetime settings. A SQLite system database (tests) gets none.
// The pool connects lazily, so building it performs no I/O.
func systemPool(cfg config.Config) (*pgxpool.Pool, error) {
	if !strings.HasPrefix(cfg.SystemDatabaseURL, "postgres") {
		return nil, nil
	}
	pc, err := pgxpool.ParseConfig(cfg.SystemDatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("worker: parse system database URL: %w", err)
	}
	pc.MaxConns = cfg.SystemPoolSize()
	pc.MaxConnLifetime = orDuration(cfg.DBMaxConnLifetime, config.DefaultDBMaxConnLifetime)
	pc.MaxConnIdleTime = orDuration(cfg.DBMaxConnIdleTime, config.DefaultDBMaxConnIdleTime)
	pc.ConnConfig.ConnectTimeout = 10 * time.Second
	pool, err := pgxpool.NewWithConfig(context.Background(), pc)
	if err != nil {
		return nil, fmt.Errorf("worker: open system database pool: %w", err)
	}
	return pool, nil
}

// orDuration returns d, or fallback when d is unset: a Config built in code
// (tests) leaves the pool timings zero.
func orDuration(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
}

type deferredExecutor struct{}

func (deferredExecutor) Execute(context.Context, channel.ExecuteRequest) (channel.ExecuteOutcome, error) {
	return channel.ExecuteOutcome{}, fmt.Errorf("worker: capability execution is not configured")
}

// guardMode reads SHADWAYD_AGENT_GUARDS. An unknown value fails the boot: a
// typo must not silently turn enforcement off.
func guardMode(v string) (agent.GuardMode, error) {
	switch v {
	case "off":
		return agent.GuardOff, nil
	case "", "warn":
		return agent.GuardWarn, nil
	case "enforce":
		return agent.GuardEnforce, nil
	default:
		return "", fmt.Errorf("worker: SHADWAYD_AGENT_GUARDS must be off, warn, or enforce, not %q", v)
	}
}
