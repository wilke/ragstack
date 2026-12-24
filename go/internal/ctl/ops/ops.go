// Package ops is one Op per verb: the half of the job engine that knows what
// a verb MEANS.
//
// An Op does exactly three things, and the split is the point:
//
//   - Validate(args) enforces contracts/ctl/openapi.yaml's `x-ctl-op-args`
//     for the verb — nothing about the host, so a malformed request is
//     refused before any lock is taken.
//   - Plan(ctx, oc, args) is a PURE function of the registry snapshot, the
//     doctor findings and the args. The engine calls it twice (once for the
//     answer, once under the locks) and refuses the job when the two plans
//     differ, so a Plan that consults the clock or the host would make every
//     job `plan_stale`.
//   - the steps a plan carries RUN through jobs.Drivers and nothing else.
//
// Where an operation is not allowed, the refusal happens HERE, at plan time,
// with a sentence that says what to do instead (`hand-started tenant;
// handover first`). Where an operation is allowed but its driver lands in
// PR-D, the plan is rendered in full and the refusal comes from the driver at
// run time — because a dry run that cannot show you the plan is worse than a
// dry run whose last steps say where they stop.
package ops

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ragstack/ragstack/internal/ctl/jobs"
	"github.com/ragstack/ragstack/internal/ctl/model"
	"github.com/ragstack/ragstack/internal/ctl/paths"
	"github.com/ragstack/ragstack/internal/ctl/registry"
	"github.com/ragstack/ragstack/internal/ctl/version"
)

// Deps are what the op registry needs to exist. Roots spells every path the
// plans name; Now is the clock the RUN halves stamp names with (a plan never
// reads it — see the package comment).
type Deps struct {
	Roots paths.Roots
	Now   func() time.Time
	// SaveFleet persists a registry change (settings-put, and every op whose
	// step writes a registry row). Nil refuses those steps with ErrRefused —
	// a plan still renders, the run says the registry writer is not wired.
	SaveFleet func(*registry.Fleet) error
	// Sealer encrypts a backup bundle's secret payload to the configured age
	// recipients. NIL means no recipients are configured, and the plan says so
	// in as many words: the bundle is written WITHOUT the tenant's secret
	// files rather than with them in the clear.
	Sealer Sealer
	// Mirror is the bare git mirror tenant worktrees hang off
	// (`/rag/repos/ragstack.git`). `tenant create` adds a worktree from it and
	// `decommission` removes one; empty means no mirror is configured, and the
	// steps that need one refuse rather than guessing at a checkout.
	Mirror string
	// MountPoint is what every rendered unit's `ConditionPathIsMountPoint`
	// names. Empty means Roots.RagRoot, which is right for the deployment.
	//
	// It is separate from Roots because a run against a SANDBOX root — the
	// selftest's `--rag-root`, a scratch tree under /rag — needs every path in
	// the unit to point at that tree while the condition still names the real
	// mount. ConditionPathIsMountPoint on a directory inside the mount is
	// false, and a unit conditioned on it never starts and never says why,
	// which is the least debuggable failure systemd has.
	MountPoint string
	// DefaultSupervisor is the supervisor `create` gives a tenant whose
	// request names none: ctl.env's CTL_DEFAULT_SUPERVISOR (api.EngineConfig
	// carries it here). Empty — and anything that is not `systemd` or
	// `instance` — means the contract's default, `systemd`.
	//
	// It is a DEPLOYMENT fact rather than a contract one. create_request.json
	// promises `systemd`; on coconut the service account has no linger, no
	// user manager and no logind session under cron, so `instance` is the only
	// supervisor that can actually start a tenant at boot. A host says so once
	// rather than every caller remembering the argument.
	DefaultSupervisor string
	// Owner is the account the ctl runs as — the `owner` a created tenant's
	// row records and the account whose units the lifecycle verbs may touch.
	// It is the PROCESS's identity (the daemon's svcbvbrc, a --direct run's
	// user), never a request argument: a sandbox created by wilke through
	// --direct that recorded svcbvbrc as its owner made doctor's
	// port_owner_mismatch red for its own processes, and refused the
	// decommission that would have removed it. Empty means svcbvbrc.
	Owner string
	// AllowedEndpointHosts is CTL_ALLOWED_ENDPOINT_HOSTS, resolved: the hosts
	// an executable-surface URL (`env set-surface`, `create --set`) may name.
	// Nil means settings.DefaultAllowedHosts — loopback and this host.
	AllowedEndpointHosts []string
	// APIBindRoots are CTL_API_BIND_ROOTS' paths (mode dropped): the roots,
	// beside the tenant's data dir, a surface PATH may be under. Nil means
	// none — only the data dir — which fails closed; the engine always sets it.
	APIBindRoots []string
	// StoreDataRoots are CTL_STORE_DATA_ROOTS: the directories a row's moved
	// qdrant dir (stores.qdrant.data_dir) may be strictly under, besides the
	// row's own data_dir (registry.Tenant.QdrantDataDirAllowed). Nil is none,
	// which admits only a dir under the row's data_dir. They are also denied
	// to every executable-surface path, with every row's qdrant dir.
	StoreDataRoots []string
	// MountOf is hostfacts' deepest-mount lookup, for the pre-start check of
	// a moved qdrant dir (a store volume that is not mounted leaves the dir on
	// the root filesystem). Nil refuses that check — a moved dir is never
	// started on a mount nobody looked at; the engine always sets it.
	MountOf func(path string) (mountPoint, fsType string, err error)
}

// Sealer is the age half of internal/ctl/seal behind a two-method seam, so
// that the ops package compiles and is tested without the crypto and so that
// a test can seal with a recognisable stand-in.
//
// There is no Open: the daemon holds no identity. It can write a bundle
// nobody but the holders of the recipient keys can read, and that asymmetry is
// the point — a control plane that could decrypt its own backups would be a
// single account holding every tenant's credentials.
type Sealer interface {
	// Seal encrypts plaintext to the configured recipients. It answers
	// ErrNoRecipients (or an error wrapping it) when there are none.
	Seal(plaintext []byte) ([]byte, error)
	// Fingerprints identifies the recipients for the plan and the log — the
	// public halves, which are not secret.
	Fingerprints() []string
}

// ErrNoRecipients is "nobody could decrypt this": the sentinel a Sealer
// answers when no age recipient is configured. The backup treats it as a
// reason to EXCLUDE the secrets and say so, never as a reason to write them
// unencrypted, and never as a job failure.
var ErrNoRecipients = errors.New("no age recipient is configured")

// noRecipients is the same question asked of an error that came from another
// package's sentinel (internal/ctl/seal has its own ErrNoRecipients, and the
// adapter that wires it may not wrap this one). It is a fallback, not the
// check: errors.Is is tried first.
func noRecipients(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "no recipient")
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// opRegistry is the jobs.Registry this package builds.
type opRegistry struct {
	ops map[string]jobs.Op
}

// NewRegistry returns every verb the control plane knows: the twenty of the
// ops endpoint's enum plus `create`, `gateway-apply` and `gateway-reload`,
// which are their own endpoints rather than verbs on a tenant.
func NewRegistry(d Deps) jobs.Registry {
	r := &opRegistry{ops: map[string]jobs.Op{}}
	add := func(verb string, destructive bool, plan planFunc) {
		spec, ok := argSchemas[verb]
		if !ok {
			panic("ops: no args schema for verb " + verb) // unreachable: both tables are in this package
		}
		r.ops[verb] = &op{verb: verb, destructive: destructive, spec: spec, plan: plan, deps: d}
	}

	// The destructive set is the plan's: an op that stops a service, destroys
	// or moves state, or withdraws a credential. `--yes-destructive <name>`
	// (confirm = the tenant name) is required for each.
	add("start", false, planStart)
	add("stop", true, planStop)
	add("restart", true, planRestart)
	add("backup", false, planBackup)
	add("restore", true, planRestore)
	add("handover", true, planHandover)
	add("migrate-local", true, planMigrateLocal)
	add("decommission", true, planDecommission)
	// purge is the ONLY op that deletes a tenant's data, and only a tenant a
	// decommission has already quarantined (ops/purge.go).
	add("purge", true, planPurge)
	add("key-mint", false, planKeyMint)
	add("key-revoke", true, planKeyRevoke)
	add("admin-add", false, planAdminAdd)
	add("admin-remove", true, planAdminRemove)
	add("sa-create", false, planSACreate)
	add("sa-disable", true, planSADisable)
	add("sa-enable", false, planSAEnable)
	add("env-set", false, planEnvSet)
	add("env-unset", true, planEnvUnset)
	add("env-normalize", false, planEnvNormalize)
	// env-pg-password is CLI-only: it rewrites secrets.env, which is 0640 and
	// owned by the tenant's own account (the daemon has READ access through an
	// ACL and nothing more), and it is a preparation op for a tenant the
	// daemon cannot supervise yet.
	add("env-pg-password", false, planEnvPGPassword)
	// env-set-surface / env-unset-surface are CLI-only AND --direct-only
	// (#714): they edit the executable-surface keys — where the process
	// connects, which files it loads — that the env API refuses for every
	// caller. Out of the ops endpoint's verb enum (POST …/ops/env-set-surface
	// is 422), and their planners refuse unless the ENGINE runs in direct
	// mode, so neither a request nor a daemon-side resume can reach them.
	add("env-set-surface", false, planEnvSetSurface)
	add("env-unset-surface", true, planEnvUnsetSurface)
	add("render-units", false, planRenderUnits)
	add("update-code", true, planUpdateCode)
	add("create", false, planCreate)
	// artifact-prepare is CLI-ONLY: it is not in the ops endpoint's verb enum
	// (api/jobs.go's opVerbs), so POST …/ops/artifact-prepare is 422 like any
	// other name that is not a verb. It runs `npm ci`, which is the one step in
	// the whole control plane that reaches the network, and it decides which
	// code a tenant may later be created from — both are trusted-operator,
	// `--direct` decisions and neither belongs on an HTTP surface a session can
	// reach.
	add("artifact-prepare", false, planArtifactPrepare)
	// image-prepare is CLI-ONLY for the same reason: it takes the PATH of an
	// image the ctl will later run, and it decides which server images a
	// tenant may be moved onto (ops/image.go).
	add("image-prepare", false, planImagePrepare)
	// create-sandbox is CLI-only for the same reason and for one more: it is
	// the verb that allocates out of the SELFTEST port range, and nothing
	// reachable over the network should be able to do that (ops/sandbox.go).
	add("create-sandbox", false, planCreateSandbox)
	// The PR-E preparation ops (ops/prepare.go). CLI-only for the reasons the
	// contract's x-ctl-cli-op-args comment gives; `set-ui-mode` is destructive
	// because its static direction stops a running dev server and moves the
	// directory nginx is serving, `set-bind` is not because it writes one
	// registry field and touches no process.
	add("set-ui-mode", true, planSetUIMode)
	add("set-bind", false, planSetBind)
	// set-supervisor writes ONE registry field and touches no process, so it
	// is not destructive; what it can do wrong is claim a supervisor this
	// account cannot act as, which its own precondition refuses.
	add("set-supervisor", false, planSetSupervisor)
	// set-store-dir writes ONE registry field (and restart_pending) for a
	// tenant whose qdrant is already stopped, and copies nothing, so it is not
	// destructive. CLI-only and --direct-only (ops/setstoredir.go).
	add("set-store-dir", false, planSetStoreDir)
	// set-store-bind writes ONE registry field (stores.bind) and restart_pending
	// and touches no process: set-bind's reasoning (ops/storebind.go).
	add("set-store-bind", false, planSetStoreBind)
	add("gateway-apply", false, planGatewayApply)
	add("gateway-reload", false, planGatewayReload)
	add("settings-put", false, planSettingsPut)
	return r
}

func (r *opRegistry) Lookup(verb string) (jobs.Op, bool) {
	o, ok := r.ops[verb]
	return o, ok
}

func (r *opRegistry) Verbs() []string {
	out := make([]string, 0, len(r.ops))
	for v := range r.ops {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// planFunc is one verb's planner.
type planFunc func(ctx context.Context, p *planner, args map[string]any) error

// op is every verb: the same three methods, a different plan.
type op struct {
	verb        string
	destructive bool
	spec        argSpec
	plan        planFunc
	deps        Deps
}

func (o *op) Verb() string      { return o.verb }
func (o *op) Destructive() bool { return o.destructive }

// CreatesTenant satisfies the engine's optional tenantCreator interface: the
// two create verbs name a tenant that does not exist yet, and every other
// verb's names one that must. The planner is where "that name is taken" is
// refused; the engine only needs to know not to 404 first.
func (o *op) CreatesTenant() bool { return o.verb == "create" || o.verb == "create-sandbox" }

func (o *op) Validate(a map[string]any) error {
	if a == nil {
		a = map[string]any{}
	}
	return o.spec.validate(a)
}

func (o *op) Plan(ctx context.Context, oc jobs.Context, args map[string]any) (*jobs.Planned, error) {
	if args == nil {
		args = map[string]any{}
	}
	if err := o.spec.validate(args); err != nil {
		return nil, err
	}
	p := newPlanner(o, oc, args)
	if err := o.plan(ctx, p, args); err != nil {
		return nil, err
	}
	return p.planned(), nil
}

// ---------------------------------------------------------------- planner

// planner accumulates the steps of one plan and the facts they share.
type planner struct {
	op   *op
	oc   jobs.Context
	args map[string]any

	tenant string
	tpaths paths.Tenant
	t      *registry.Tenant
	// sup is HOW this tenant's legs are started and stopped
	// (ops/supervisor.go). NIL for a `manual` row — a tenant somebody else
	// started — which every lifecycle verb refuses by name.
	sup      supervisor
	steps    []jobs.Step
	warnings []string
	locks    []model.LockName
	secrets  func() []model.Secret
	result   map[string]any
	// pendingEnv is the PUBLIC tenant.env a create (or `restore --as`) is
	// about to write for pendingEnvTenant: an image-mode API launch planned in
	// the same job derives its binds from it, because the file does not exist
	// yet when the plan is made (apiPublicEnv).
	pendingEnv       map[string]string
	pendingEnvTenant string
	// bundleKindName is the kind of the bundle this plan's backup steps write
	// (backupPlanArgs.Kind); empty is `backup`.
	bundleKindName string
}

func newPlanner(o *op, oc jobs.Context, args map[string]any) *planner {
	p := &planner{op: o, oc: oc, args: args, result: map[string]any{}}
	if oc.Tenant != nil {
		p.t = oc.Tenant
		p.tenant = oc.Tenant.Name
		p.tpaths = oc.Tenant.Paths(oc.Roots)
		p.sup = supervisorFor(oc.Tenant.Supervisor)
	}
	return p
}

// stampFormat is the timestamp component of every generated name (bundle
// ids, snapshot repos, .bak- suffixes).
const stampFormat = "20060102T150405Z"

// stampOf is the RUN-time clock: the engine's Context clock when it set one,
// else the registry's own. A plan must never call it (see the package
// comment); the steps do.
func (p *planner) stampOf(sc *jobs.StepContext) string {
	if sc != nil && sc.Ops.Now != nil {
		return sc.Ops.Now().UTC().Format(stampFormat)
	}
	return p.op.deps.now().UTC().Format(stampFormat)
}

// need records the locks this op takes. The engine orders them.
func (p *planner) need(locks ...model.LockName) { p.locks = append(p.locks, locks...) }

// warn adds a plan-level warning.
func (p *planner) warn(format string, a ...any) {
	p.warnings = append(p.warnings, fmt.Sprintf(format, a...))
}

// refuse is the plan-time "no": a capability, ownership, containment or
// fencing rule, answered 409 `refused`.
func (p *planner) refuse(format string, a ...any) error {
	return fmt.Errorf("%w: %s", jobs.ErrRefused, fmt.Sprintf(format, a...))
}

// step is the spec of one planned step: what it says it will do, and the two
// or three functions that do it.
type step struct {
	Kind        string
	Title       string
	Destructive bool
	Targets     []string
	WouldWrite  []model.WouldWrite
	WouldRun    []model.WouldRun
	Warnings    []string
	Run         jobs.StepFunc
	Rollback    jobs.StepFunc
	Reconcile   func(ctx context.Context, sc *jobs.StepContext) (jobs.Reconciliation, error)
	Cutover     bool
}

// add appends a step, numbering it.
func (p *planner) add(s step) {
	run := s.Run
	if run == nil {
		run = func(context.Context, *jobs.StepContext) (string, error) { return "nothing to do", nil }
	}
	p.steps = append(p.steps, jobs.Step{
		Plan: model.PlannedStep{
			N:           len(p.steps) + 1,
			Kind:        s.Kind,
			Title:       s.Title,
			Destructive: s.Destructive,
			Targets:     nonNilStrings(s.Targets),
			WouldWrite:  nonNilWrites(s.WouldWrite),
			WouldRun:    nonNilRuns(s.WouldRun),
			Warnings:    nonNilStrings(s.Warnings),
		},
		Run:       run,
		Rollback:  s.Rollback,
		Reconcile: s.Reconcile,
		Cutover:   s.Cutover,
	})
}

// skip records a step the plan will NOT take, and why. It is a step rather
// than a warning because the operator asked for something and has to see it
// answered: "qdrant is shared, capabilities.stop is false, so it is left
// running" is an outcome, not a footnote.
func (p *planner) skip(kind, title, why string, targets ...string) {
	p.add(step{
		Kind: kind, Title: title, Targets: targets, Warnings: []string{why},
		Run: func(_ context.Context, sc *jobs.StepContext) (string, error) {
			sc.Logf("skipped: %s", why)
			return "skipped: " + why, nil
		},
	})
}

// planned assembles the contract Plan and the executable steps.
func (p *planner) planned() *jobs.Planned {
	steps := make([]model.PlannedStep, 0, len(p.steps))
	for _, s := range p.steps {
		steps = append(steps, s.Plan)
	}
	tenant := model.NullString(p.tenant)
	confirm := model.NullString("")
	if p.op.destructive {
		// The plan's rule: a destructive tenant op is confirmed by typing the
		// tenant's name (the CLI's `--yes-destructive <name>`); a fleet-scoped
		// one by typing what it acts on.
		if p.tenant != "" {
			confirm = model.NullString(p.tenant)
		} else {
			confirm = model.NullString("gateway")
		}
	}
	var regGen int64
	if p.oc.Fleet != nil {
		regGen = p.oc.Fleet.Generation
	}
	plan := model.Plan{
		Op:                 p.op.verb,
		Tenant:             tenant,
		RegistryGeneration: regGen,
		SchemaVersion:      version.SchemaVersion,
		Doctor:             p.oc.Doctor,
		RequiresConfirm:    p.op.destructive,
		ConfirmValue:       confirm,
		Steps:              steps,
		Warnings:           nonNilStrings(p.warnings),
	}
	// The digest is jobs.PlanHash's, not a second implementation of the same
	// spec. The engine recomputes it under the locks and refuses when the two
	// differ, so a planner that hashed the plan its OWN way would make
	// `plan_stale` fire on every job — or, worse, not fire when the plan
	// really had moved.
	if h, err := jobs.PlanHash(plan, redactArgs(p.oc, p.args)); err == nil {
		plan.PlanHash = h
	} else {
		p.warn("the plan hash could not be computed: " + err.Error())
	}
	result := p.result
	return &jobs.Planned{
		Plan:    plan,
		Steps:   p.steps,
		Locks:   p.locks,
		Secrets: p.secrets,
		Result:  func() map[string]any { return result },
	}
}

// ---------------------------------------------------------------- previews

// maxPreview is plan.json's cap on would_write[].preview.
const maxPreview = 64 << 10

// preview renders a file the plan would write, through the redactor and
// capped. It is the ONLY way an op puts file content in a plan.
func (p *planner) preview(path string, mode string, content []byte) model.WouldWrite {
	text := string(content)
	if p.oc.Redactor != nil {
		text = p.oc.Redactor.Redact(text)
	}
	if len(text) > maxPreview {
		text = text[:maxPreview]
	}
	return model.WouldWrite{Path: path, Mode: mode, Preview: model.NullString(text)}
}

// secretWrite is a file whose CONTENT is a credential: the plan names the
// path and the mode and nothing else, because plan.json's preview is null for
// secret-bearing content and because a preview is exactly the place a minted
// key would leak into an audit row.
func secretWrite(path, mode string) model.WouldWrite {
	return model.WouldWrite{Path: path, Mode: mode, Preview: model.NullString("")}
}

func redactArgs(oc jobs.Context, args map[string]any) map[string]any {
	if oc.Redactor == nil {
		return args
	}
	return oc.Redactor.RedactArgs(args)
}

// ---------------------------------------------------------------- misc

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilWrites(w []model.WouldWrite) []model.WouldWrite {
	if w == nil {
		return []model.WouldWrite{}
	}
	return w
}

func nonNilRuns(r []model.WouldRun) []model.WouldRun {
	if r == nil {
		return []model.WouldRun{}
	}
	return r
}

// owner is Deps.Owner with the deployment default applied.
func (d Deps) owner() string {
	if d.Owner == "" {
		return "svcbvbrc"
	}
	return d.Owner
}
