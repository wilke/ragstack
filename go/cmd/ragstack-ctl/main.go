// ragstack-ctl — tenant control plane CLI (plan v3).
//
// Exit codes: 0 ok · 1 error · 2 usage · 3 refused (including a job that was
// CANCELLED — an operation somebody declined to finish) · 4 job failed or
// rolled back · 5 job interrupted · 6 job parked at its cutover · 7 --wait
// timed out. The read surface produces 0/1/2/3; the operation groups (PR-C)
// add 4, 5, 6 and 7 under --wait, where the exit code IS the job's outcome.
//
// 6 and 7 are distinct on purpose. `awaiting_cutover` is not success: the job
// did exactly what `migrate-local` plans, and it is now WAITING for
// `job continue` — a script that read it as 0 would report a half-migrated
// tenant as a finished migration. And a --wait that ran out of time is not the
// same event as a control plane that could not be reached (1): the job is
// still running, and the next move is `job show`, not a retry.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ragstack/ragstack/internal/ctl/adopt"
	"github.com/ragstack/ragstack/internal/ctl/api"
	"github.com/ragstack/ragstack/internal/ctl/doctor"
	"github.com/ragstack/ragstack/internal/ctl/fleet"
	"github.com/ragstack/ragstack/internal/ctl/hostfacts"
	"github.com/ragstack/ragstack/internal/ctl/logs"
	"github.com/ragstack/ragstack/internal/ctl/model"
	"github.com/ragstack/ragstack/internal/ctl/paths"
	"github.com/ragstack/ragstack/internal/ctl/registry"
	"github.com/ragstack/ragstack/internal/ctl/render"
	"github.com/ragstack/ragstack/internal/ctl/version"
)

const (
	exitOK      = 0
	exitError   = 1
	exitUsage   = 2
	exitRefused = 3
	// exitJobFailed and exitJobInterrupted are only ever produced by --wait:
	// they are the JOB's outcome, not the request's, and a script that
	// distinguishes them is the difference between "retry it" (interrupted,
	// reservations still held) and "look at why it failed".
	exitJobFailed      = 4
	exitJobInterrupted = 5
	// exitJobAwaitingCutover is a job that reached its cutover and parked.
	// It used to be 0, which told a script that a migration waiting for
	// `job continue` had finished. (No handover phase parks: see
	// ops/handover.go — a soak must not hold the fleet's registry lock.)
	exitJobAwaitingCutover = 6
	// exitWaitTimeout is --wait giving up. The JOB is fine — this is the
	// client's clock, not the control plane's answer — so it is not 1, which
	// means "nothing was said at all".
	exitWaitTimeout = 7
)

var stdout io.Writer = os.Stdout
var stderr io.Writer = os.Stderr

func usage() {
	fmt.Fprint(stderr, `usage: ragstack-ctl [--json] [--registry PATH] <group> <verb> [args] [flags]

  version                                   build identity (JSON)
  paths validate <name>                     tenant-name grammar + reserved list
  render tenant-env <name> [--index N] [--rag-root R] [--store sqlite|postgres --pg-host H --pg-port P]
  render up-sh <name> [--index N] [--rag-root R] [--images DIR] [--es-heap SIZE]
  render down-sh <name>
                                            a tenant the registry knows is rendered FROM its row;
                                            --index/--es-heap are for a name it does not know yet
  render units <name> --registry PATH [--allow-non-loopback-bind]
                                            per-tenant systemd --user units
  render nginx tenants|static [--registry PATH] [--proxy-dir DIR]
                                            the two generated gateway includes; the positional
                                            selects which (--kind is the explicit alternative and
                                            must agree with it). --proxy-dir is the tree the
                                            rendered include lines name — the same flag, and the
                                            same meaning, as gateway render.

  adopt <name> --data-dir D --worktree W [--manifest-name M] [--ui-mode M] [--ui-port P] [--force]
        [--readopt] [--confirm-stores qdrant,elasticsearch,postgres] --preview|--commit
                                            read a hand-started tenant into a registry row.
                                            --ui-mode is static|dev|external and defaults to dev when
                                            --ui-port is given, external when it is not. static is a
                                            vite build nginx serves from <data-dir>/ui/dist and takes
                                            NO --ui-port (the pair is a usage error); its dist has to
                                            exist, or the preview raises ui_dist_missing (error).
                                            --confirm-stores re-verifies each named EXCLUSIVE leg from /proc
                                            (exactly one process on the port, an argv that binds a path under
                                            the tenant's data dir, no other registry row naming it) and then
                                            sets capabilities.{stop,snapshot,restore} on it. purge stays false;
                                            a shared leg is refused; it is all-or-nothing across the legs.
  adopt-all --preview|--commit [--spec FILE] [--force] [--repair-projection] [--readopt] [--confirm-stores …]
                                            the four live coconut tenants in one batch (see below).
                                            --spec entries take an optional ui_mode field with the same
                                            meaning as --ui-mode.
  registry repair [--registry PATH]         rewrite manifest.tsv FROM the registry (explicit, destructive)
  registry validate [--registry PATH]       load the registry as every reader does (contract + invariants); writes nothing
  doctor [<name>] [--op VERB] [--json]      diagnose the host/a tenant (exit 3 when red)
  wait-ready <name> [--timeout S]           block until the tenant's own stores answer (unit ExecStartPre)
  es-seed-config <name> [--rag-root DIR]    seed an empty ES config bind from the image (unit ExecStartPre)
  fleet status [--json]                     the dashboard view: host band + one row per tenant
  fleet artifact prepare --tag REF          resolve, check out and npm ci a release (CLI-only)
  fleet artifact list [--json]              the prepared artifacts
  fleet image prepare --sif PATH            verify (sha256, receipt, labels, mirror) and store a built
                                            server image (CLI-only; the first one is a one-way door:
                                            older ctl binaries cannot read the registry after it)
  fleet image list [--json]                 the prepared server images
  fleet grant --user NAME [--roots A,B,C] [--recursive] [--revoke] [--dry-run]
                                            POSIX-ACL access to the managed roots for a service
                                            account. LOCAL action, run as the path OWNER — only an
                                            owner may set an ACL, and the daemon runs as the account
                                            being granted. There is no setfacl on this host.
  fleet start --all                         start every tenant whose desired_boot is enabled, in
                                            display order; idempotent, so a periodic run is the
                                            watchdog a host without a user manager needs
  fleet stop --all --yes-destructive all    stop every tenant the ctl supervises, in reverse order
  fleet enable-boot --cron|--no-cron [--dry-run]
                                            add or remove the ONE marked @reboot line in this
                                            account's crontab (every other line is untouched).
                                            This host's only boot hook: cron gets no logind
                                            session, so systemctl --user cannot be driven from it
  fleet backup-identity init [--dry-run]    generate the ctl's age backup identity (0600) and add its
                                            public recipient to backup-recipients.txt; backups then
                                            seal tenants' secrets (restart the daemon to pick it up)
  tenant create <name> --artifact ID | --image NAME [--artifact ID]
                [--identity bvbrc|none] [--admin-subject S]… [--sa subject:role:purpose]…
                [--key label:role]… [--set K=V]… [--template-from T] [--ui-mode static|dev|external]
                [--es-heap 1g] [--postgres sqlite|local] [--no-start] [--no-gateway]
                [--credentials-file PATH]
                                            allocate, provision, start and route a new tenant;
                                            waits, and delivers the minted credentials ONCE
                                            (to PATH, 0600, when given; else to stdout)
  tenant list [--json]                      every tenant in display order
  tenant show <name> [--json]               one tenant: summary, live status, units, drift
  tenant logs <name> --file api|qdrant|es|es-out|es-err|ui [--lines N]
                                            bounded, redacted tail (never the on-disk path);
                                            es = the store's best log (its instance's stdout
                                            under the ctl's apptainer config dir first, the
                                            GC stream last); es-out / es-err = the ES
                                            instance's own stdout / stderr, where ES says
                                            why it exited

  tenant start|restart <name> [--only api,ui,qdrant,es] [--force]
  tenant stop <name> [--only …] [--keep-enabled] [--force]
  tenant backup <name> [--fence] [--tar] [--scope config,state] [--secrets include|skip|require]
                                            only a FENCED bundle can be verified; --scope
                                            config,state is the LIGHT bundle (config + sealed
                                            secrets + sqlite state + the rollback descriptor,
                                            no store snapshots, no fence, seconds); --secrets
                                            require refuses unless a backup recipient exists
  tenant restore <name> --from <bundle-id> --as <fresh-tenant> [--credentials-file PATH]
  tenant decommission <name> [--archive=false]
                                            quarantine (rename, never delete). Archives first by
                                            default: a fenced, checked backup with the secrets
                                            sealed (needs a backup recipient), API left down;
                                            --archive=false uses the existing fenced bundle
                                            the tenant operations. Each posts one
                                            op_request to the daemon and is answered
                                            with a Plan (--dry-run) or a Job.
  tenant update-code <name> --image NAME [--artifact ID] [--no-rebuild-ui]
                                            move the API onto a prepared server image in ONE
                                            job (a worktree tenant is migrated by it): pre-update
                                            bundle, image proof, worktree at the image's commit,
                                            UI rebuilt from --artifact, stop, registry swap, start,
                                            /v1/version proved; any failure rolls it all back
  tenant purge <name> [--keep-archive]      DELETE a quarantined tenant: its data tree, worktree,
                                            units dir and (unless --keep-archive) its bundles,
                                            then its row; a production block leaves a tombstone.
                                            The only destructive op; irreversible

  tenant set-ui-mode <name> static|external [--ui-port P]
                                            how the UI is served. static BUILDS it from the
                                            tenant's worktree, installs <data_dir>/ui/dist,
                                            stops that tenant's Vite server by port AND
                                            identity, publishes a gateway generation and
                                            proves GET /ragstack/<name>/ui/ = 200. external
                                            is registry-only: nothing is built or stopped.
  tenant set-bind <name> 127.0.0.1|0.0.0.0  the address the API binds. Registry only
                                            (api.bind is where both launch paths read it);
                                            effective at the next restart.
  tenant set-store-bind <name> loopback|all where the tenant's OWN qdrant and elasticsearch
                                            listen (stores.bind; absent = loopback).
                                            Registry only; effective at each store's
                                            next start.
                                            All three are CLI-only: --direct is implied and
                                            --server is refused. The first two are the ops
                                            run on a tenant BEFORE its handover.

  key mint <tenant> <label> --role admin|user [--restart] [--credentials-file PATH]
                                            waits, and delivers the minted value ONCE (to
                                            PATH, 0600, when given; else to stdout)
  key revoke <tenant> <id> [--restart]
  admin add|remove <tenant> <subject>       ADMIN_SUBJECTS in tenant.env (comma or JSON form);
                                            pending until the API restarts
  sa create <tenant> <subject> --role admin|user [--purpose TEXT]
  sa disable|enable <tenant> <subject>
  env set <tenant> KEY VALUE                a PUBLIC-class key only
  env unset <tenant> KEY
  env normalize <tenant>
  units render|diff|apply <tenant>          render|diff plan only; apply writes + daemon-reload

  job list [--tenant T] [--state S] [--limit N]
  job show <id>
  job log <id> <n> [--lines N]
  job secrets <id> [--credentials-file PATH]
                                            a job's minted credentials, once (15-minute window)
  job resume|continue|cancel <id>

flags every operation accepts:
  --server URL              default http://127.0.0.1:23990 (or $CTL_URL)
  --api-key-file F          the ctl key, sent as X-API-Key (or $RAGSTACK_CTL_API_KEY)
  --direct                  run the engine in this process instead of calling the daemon
  --dry-run                 print the Plan and change nothing
  --yes                     answer a plan's confirm with "yes"
  --yes-destructive NAME    answer a destructive plan's confirm with NAME
  --wait                    follow the job; the exit code is its outcome
  --force-with-doctor-diff HASH   accept a YELLOW doctor (never a red one)
  --idempotency-key KEY     retry key. When absent one is DERIVED from the
                            operation, the tenant, the arguments and the local
                            user, and printed on stderr — so re-running the
                            same command (a script's retry, a re-typed line)
                            returns the ORIGINAL job instead of starting a
                            second one
  --new-key                 mint a random idempotency key instead: run this
                            operation AGAIN, deliberately, with the same
                            arguments as a run that already happened
  --json                    the raw Plan/Job document instead of the summary

  serve [--listen 127.0.0.1:23990] [--fake-drivers] [--registry PATH] [--rag-root DIR]
                                            the read-only control-plane HTTP API (PR-A)

  gowe render <tenant> [--json] [--python P] [--worktree D] [--image-dirs A,B]
                                            what the tenant's API registers with GoWe: each
                                            workflow's text sha256 (the content hash GoWe mints
                                            its id from), its dockerPull, and whether the image
                                            in GOWE_IMAGE_DIRS is the build its receipt describes
                                            (ADR-0010 decision 7). Runs the tenant's own python
                                            against its checkout — one implementation, the one
                                            the boot runs. Exit 3 on any problem.

  gateway render [--out DIR]                render the next gateway generation
  gateway diff                              unified diff vs the published generation (or the live maps)
  gateway apply [--dry-run] [--yes] [--expect-bodies DIR]
                                            publish: stage + nginx -t, switch, HUP, probe, revert on failure
  gateway status [--json]                   published generation, txn state, nginx master, routes
  gateway rollback [--to N]                 switch back + HUP + probe
  gateway repair                            put the current pointer back on the last verified generation

  audit list [--tenant T] [--since RFC3339] [--limit N]
                                            audit rows over GET /v1/audit (operator, redacted), newest
                                            first. The sanctioned read: never open jobs.db with
                                            sqlite3/python (#716)

  backup list [<tenant>]                    every bundle on this host: id, kind, fenced, checked, verified, size
  backup verify <tenant> <bundle-id>        the deep check without a restore: hashes, manifest schema, leg
                                            records, snapshot structure; marks it "checked" (manifest + the
                                            row's last_backup). "verified" is still only "tenant restore --as"
  backup prune <tenant> --dry-run           what a retention pass WOULD remove. v1 removes nothing:
                                            --dry-run is required and deletion is an operator's own rm

  selftest [--keep] [--with-gateway] [--artifact ID] [--postgres local] [--fixture PATH]
                                            create a SANDBOX tenant (ctltest-*, ports 26000-26099),
                                            ingest a fixture, back it up fenced, stop it, restore it
                                            into a second sandbox, quarantine both and prove the host
                                            is clean. Runs the engine IN THIS PROCESS: no --server.
  selftest --boot                           the boot checklist only: linger, the user@ drop-in,
                                            is-enabled and default.target for every tenant whose row
                                            says desired_boot enabled (exit 3 on any FAIL)
  selftest --sweep                          remove the quarantined ctltest-* trees and registry rows
                                            a previous run left behind, and nothing else

adopt-all on coconut adopts, in this order (data dirs and worktrees derived
from --rag-root, i.e. /rag by default):

  lucid-next  --data-dir /rag/data/tenants/lucid --manifest-name lucid \
              --worktree /rag/repos/tenants/lucid-next --ui-port 5211
  asm-next    --data-dir /rag/data/tenants/asm   --manifest-name asm \
              --worktree /rag/repos/tenants/asm-next  --ui-port 5212
  dev         --data-dir /rag/data/tenants/dev   --worktree /rag/repos/tenants/dev  --ui-port 8090
  demo        --data-dir /rag/data/tenants/demo  --worktree /rag/repos/tenants/demo --ui-port 5210

  ragstack-ctl adopt-all --preview --registry /tmp/preview.json   # nothing written
  ragstack-ctl adopt-all --commit  --registry /tmp/preview.json   # writes that file + its manifest.tsv

--preview writes nothing at all; --commit writes ONLY the registry file named
by --registry and the manifest.tsv beside it. Point --registry at a scratch
path to rehearse. --commit REFUSES (exit 3) when the preview raised any
error-level finding — a disallowed store URL, an unattributable API port —
unless --force says to record the row anyway.

A read NEVER rewrites manifest.tsv: a reader that repaired the projection
would truncate a live four-row manifest down to a one-tenant registry, and the
next apptainer/new-tenant.sh would reissue index 0 onto a live tenant's ports.
A stale projection is reported by every read and repaired only by
"registry repair" (or "adopt-all --commit --repair-projection").

exit: 0 ok · 1 error · 2 usage · 3 refused (doctor red, a manifest that does
not reconcile, a stale projection, a tenant already adopted, an operation the
daemon declined, a job that was cancelled) · 4 the job failed or rolled back
(--wait) · 5 the job was interrupted (--wait) · 6 the job is parked at its
cutover and needs "job continue" (--wait) · 7 --wait ran out of time and the
job is still going ("job show <id>")

Renderers print dry-run placeholders (<GENERATED:*>) — never real secrets.
`)
}

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	global := flag.NewFlagSet("ragstack-ctl", flag.ContinueOnError)
	global.SetOutput(stderr)
	jsonOut := global.Bool("json", false, "machine-readable output")
	registryPath := global.String("registry", paths.NewRoots("/rag", paths.Overrides{}).Registry(), "registry.json path")
	globalRagRoot := global.String("rag-root", "/rag", "deployment root")
	global.Usage = usage
	if err := global.Parse(args); err != nil {
		return exitUsage
	}
	rest := global.Args()
	if len(rest) == 0 {
		usage()
		return exitUsage
	}
	switch rest[0] {
	case "version":
		return cmdVersion(*jsonOut)
	case "paths":
		return cmdPaths(rest[1:])
	case "render":
		return cmdRender(rest[1:], *registryPath, *globalRagRoot)
	case "adopt":
		return cmdAdopt(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "adopt-all":
		return cmdAdoptAll(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "registry":
		return cmdRegistry(rest[1:], *registryPath, *globalRagRoot)
	case "doctor":
		return cmdDoctor(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "fleet":
		return cmdFleet(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "tenant":
		return cmdTenant(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "wait-ready":
		return cmdWaitReady(rest[1:], *registryPath, *globalRagRoot)
	case "es-seed-config":
		return cmdESSeedConfig(rest[1:], *registryPath, *globalRagRoot)
	case "serve":
		return api.RunServe(rest[1:])
	case "gateway":
		return cmdGateway(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "gowe":
		return cmdGowe(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "key":
		return cmdKey(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "admin":
		return cmdAdmin(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "sa":
		return cmdSA(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "env":
		return cmdEnv(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "units":
		return cmdUnits(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "job":
		return cmdJob(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "audit":
		return cmdAudit(rest[1:], *jsonOut)
	case "backup":
		return cmdBackup(rest[1:], *registryPath, *globalRagRoot, *jsonOut)
	case "selftest":
		return cmdSelftest(rest[1:], *registryPath, *globalRagRoot)
	case "help", "-h", "--help":
		usage()
		return exitOK
	default:
		fmt.Fprintf(stderr, "ragstack-ctl: unknown command %q\n", rest[0])
		usage()
		return exitUsage
	}
}

func cmdVersion(_ bool) int {
	// Always JSON: the plan defines `version` as {version, commit, built_at, go, schema_version}.
	enc := json.NewEncoder(stdout)
	if err := enc.Encode(version.Info()); err != nil {
		return fail(err)
	}
	return exitOK
}

func cmdPaths(args []string) int {
	if len(args) != 2 || args[0] != "validate" {
		fmt.Fprintln(stderr, "usage: ragstack-ctl paths validate <name>")
		return exitUsage
	}
	if err := paths.ValidateName(args[1]); err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	fmt.Fprintf(stdout, "ok: %s\n", args[1])
	return exitOK
}

func cmdRender(args []string, registryPath, ragRoot string) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: ragstack-ctl render tenant-env|up-sh|down-sh|units|nginx …")
		return exitUsage
	}
	kind, args := args[0], args[1:]
	fs := flag.NewFlagSet("render "+kind, flag.ContinueOnError)
	fs.SetOutput(stderr)
	index := fs.Int("index", 0, "port-block index (base 24000 + 20*index)")
	root := fs.String("rag-root", ragRoot, "deployment root")
	store := fs.String("store", render.StoreSQLite, "sqlite|postgres|postgres-local")
	pgHost := fs.String("pg-host", "", "postgres host (store=postgres; postgres-local is always localhost)")
	pgPort := fs.String("pg-port", "5432", "postgres port (store=postgres; postgres-local uses the block's +5)")
	images := fs.String("images", "", "RAG_IMAGES (default <rag-root>/apptainer/images)")
	esHeap := fs.String("es-heap", "512m", "Elasticsearch heap")
	reg := fs.String("registry", registryPath, "registry.json path")
	nginxKind := fs.String("kind", "tenants", "tenants|static")
	// `render nginx` and `gateway render` render the SAME two files and must
	// agree about the proxy tree those files name. This flag was missing here,
	// so `render nginx static --proxy-dir <checkout>` silently emitted
	// `include /rag/config/proxy/snippets/cors.conf` — the deployed tree —
	// while `gateway render --proxy-dir <checkout>` emitted the checkout's.
	// Two renderers answering one question differently is how a diff against a
	// branch reads clean and then fails on the host.
	proxyDir := fs.String("proxy-dir", "", "nginx tree the generated includes name (default <rag-root>/config/proxy)")
	// Off by default on purpose: see render.UnitConfig.AllowNonLoopbackBind.
	// The adopted tenants really do bind 0.0.0.0 today, so rendering their
	// units is a deliberate act an operator has to name.
	allowBind := fs.Bool("allow-non-loopback-bind", false, "render an api unit whose --host is not loopback (this host is internet-reachable)")

	// Accept the positional name before or after the flags.
	var name string
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if name == "" && fs.NArg() > 0 {
		name = fs.Arg(0)
	}
	roots := paths.NewRoots(*root, paths.Overrides{ProxyDir: *proxyDir})
	if *images == "" {
		*images = roots.ImagesDir
	}

	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	switch kind {
	case "tenant-env", "up-sh", "down-sh":
		if name == "" {
			fmt.Fprintf(stderr, "usage: ragstack-ctl render %s <name> [flags]\n", kind)
			return exitUsage
		}
		if err := paths.ValidateName(name); err != nil {
			return fail(err)
		}
		// A tenant the registry knows is rendered FROM its row. These three
		// renderers stamp a tenant's own ports, data dir and ES heap into
		// files an operator then compares against what is on disk, and
		// building them from the flag defaults instead meant every such
		// render of a real tenant printed index 0 (ports 24000-24005) and a
		// 512m heap — a diff against the live file that is pure noise, or
		// worse, a bin/up.sh that starts a tenant's stores on another
		// tenant's ports. --index and --es-heap stay for the greenfield case
		// (a tenant that does not exist yet) and are refused for a row that
		// does: the registry is the allocator, not the command line.
		t, err := tenantForRender(*reg, *root, name, roots, *index, *esHeap, set)
		if err != nil {
			return fail(err)
		}
		heap := *esHeap
		if e := t.Stores.Elasticsearch; !set["es-heap"] && string(e.Heap) != "" {
			heap = string(e.Heap)
		}
		var out []byte
		switch kind {
		case "tenant-env":
			out, err = render.TenantEnv(t, render.EnvOptions{DryRun: true, StoreKind: *store, PGHost: *pgHost, PGPort: *pgPort})
		case "up-sh":
			// DryRun: the CLI never has the tenant's real secrets, so the
			// dedicated instance's POSTGRES_PASSWORD renders as the same
			// <GENERATED:…> placeholder the script's --dry-run prints.
			out, err = render.UpSh(t, render.StoreOptions{Images: *images, ESHeap: heap, StoreKind: *store, DryRun: true})
		case "down-sh":
			out, err = render.DownSh(t, render.StoreOptions{StoreKind: *store})
		}
		if err != nil {
			return fail(err)
		}
		_, _ = stdout.Write(out)
		return exitOK
	case "units":
		if name == "" {
			fmt.Fprintln(stderr, "usage: ragstack-ctl render units <name> --registry PATH")
			return exitUsage
		}
		f, err := registry.LoadNoRepair(*reg)
		if err != nil {
			return fail(err)
		}
		t, ok := f.Tenants[name]
		if !ok {
			return fail(fmt.Errorf("tenant %q not in %s", name, *reg))
		}
		units, err := render.Units(t, render.UnitConfig{RagRoot: f.RagRoot, AllowNonLoopbackBind: *allowBind})
		if err != nil {
			return fail(err)
		}
		names := make([]string, 0, len(units))
		for n := range units {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintf(stdout, "-- unit: %s --\n", n)
			_, _ = stdout.Write(units[n])
			fmt.Fprintln(stdout)
		}
		return exitOK
	case "nginx":
		f, err := registry.LoadNoRepair(*reg)
		if err != nil {
			return fail(err)
		}
		// The positional SELECTS the kind: `render nginx static` must render
		// the snippet. It used to be parsed and then dropped on the floor, so
		// that command printed the tenant maps instead — a renderer quietly
		// answering a question nobody asked.
		nk := *nginxKind
		if name != "" {
			if set["kind"] && name != *nginxKind {
				return fail(fmt.Errorf("render nginx: positional %q and --kind %q disagree", name, *nginxKind))
			}
			nk = name
		}
		// roots.ProxyDir, the same value gateway.Render passes: `--proxy-dir`
		// has to mean the same thing in both commands.
		cfg := render.NginxConfig{ProxyDir: roots.ProxyDir}
		var out []byte
		switch nk {
		case "tenants":
			out, err = render.NginxTenants(f, cfg)
		case "static":
			out, err = render.NginxStatic(f, cfg)
		default:
			return fail(fmt.Errorf("unknown nginx kind %q (tenants|static)", nk))
		}
		if err != nil {
			return fail(err)
		}
		_, _ = stdout.Write(out)
		return exitOK
	default:
		fmt.Fprintf(stderr, "ragstack-ctl render: unknown renderer %q\n", kind)
		return exitUsage
	}
}

// tenantForRender resolves the tenant the three script renderers render.
//
// A row in the registry wins: its ports, data dir and manifest name are the
// allocation of record, and rendering anything else for a tenant that exists
// produces a file that disagrees with the one on disk. Only a name the
// registry does not know is greenfield, and only there do --index and
// --es-heap mean anything — quoting them at an existing tenant is refused
// rather than silently ignored, because "ignored" is how an operator comes to
// believe they moved a tenant's port block.
//
// A registry that cannot be read at all (no file yet, on a host that has never
// run adopt) is not an error here: it means no tenant is known, which is the
// greenfield answer.
func tenantForRender(registryPath, ragRoot, name string, roots paths.Roots, index int, esHeap string, set map[string]bool) (*registry.Tenant, error) {
	f, err := registry.LoadNoRepair(resolveRegistry(registryPath, ragRoot))
	if err == nil {
		if t, ok := f.Tenants[name]; ok {
			for _, flag := range []string{"index", "es-heap"} {
				if set[flag] {
					return nil, fmt.Errorf("tenant %q is in %s: --%s is for a tenant that does not exist yet — its port block and heap come from the registry", name, registryPath, flag)
				}
			}
			return t, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	tp := paths.TenantPaths(roots, name, name)
	return &registry.Tenant{Name: name, ManifestName: name, DataDir: tp.DataDir, Ports: paths.Block(index)}, nil
}

// esSeedConfig is the seam the test replaces: the one command this binary
// runs. It is argv-only — no shell, no string the tenant's own configuration
// could reach — because it runs from a unit's ExecStartPre as the service
// account.
var esSeedConfig = func(bin string, args ...string) error {
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd.Run()
}

// esSeedMaxMapCount is the second seam: the host's vm.max_map_count.
var esSeedMaxMapCount = func(roots paths.Roots) (int, error) {
	return hostfacts.NewReal(roots).SysctlMaxMapCount()
}

// cmdESSeedConfig is the ES unit's ExecStartPre, and the unit's port of the
// two things bin/up.sh did before starting Elasticsearch and the unit did not:
//
//   - Seed the config bind. The unit binds <data_dir>/elasticsearch/config
//     over the image's /usr/share/elasticsearch/config, so an EMPTY host
//     directory leaves ES with no jvm.options, no log4j2.properties and no
//     elasticsearch.yml, and it exits before it can say why. Seeding copies
//     the image's own copy of that directory out once; a directory that
//     already holds anything is left strictly alone (an operator's
//     elasticsearch.yml is never overwritten).
//   - Warn when vm.max_map_count is below what ES requires. It is a warning,
//     not a refusal: the value is the host admin's to set (this host's
//     default is 65530), doctor raises it as an error for `start`, and a
//     preflight that REFUSED here would take the store down on a reboot that
//     lost the sysctl rather than let it try.
//
// Exit 0 when there was nothing to do or the seed succeeded, 1 when it failed.
func cmdESSeedConfig(args []string, registryPath, ragRoot string) int {
	fs := flag.NewFlagSet("es-seed-config", flag.ContinueOnError)
	fs.SetOutput(stderr)
	reg := fs.String("registry", registryPath, "registry.json path")
	root := fs.String("rag-root", ragRoot, "deployment root")
	apptainerBin := fs.String("apptainer", "/usr/bin/apptainer", "apptainer binary")

	var name string
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if name == "" {
		fmt.Fprintln(stderr, "usage: ragstack-ctl es-seed-config <name> [--rag-root DIR]")
		return exitUsage
	}
	roots := paths.NewRoots(*root, paths.Overrides{})
	f, err := registry.LoadNoRepair(resolveRegistry(*reg, *root))
	if err != nil {
		return fail(err)
	}
	t, ok := f.Tenants[name]
	if !ok {
		fmt.Fprintf(stderr, "ragstack-ctl: tenant %q is not in the registry\n", name)
		return exitError
	}
	if n, err := esSeedMaxMapCount(roots); err == nil && n > 0 && n < doctor.MinVMMaxMapCount {
		fmt.Fprintf(stderr, "ragstack-ctl es-seed-config: WARNING vm.max_map_count=%d is below %d — Elasticsearch will fail its bootstrap checks; fix once with: sudo sysctl -w vm.max_map_count=%d\n",
			n, doctor.MinVMMaxMapCount, doctor.MinVMMaxMapCount)
	}
	e := t.Stores.Elasticsearch
	if e.Ownership != registry.OwnershipExclusive {
		fmt.Fprintf(stdout, "%s: elasticsearch is not exclusively owned — nothing to seed\n", name)
		return exitOK
	}
	cfgDir := filepath.Join(t.DataDir, "elasticsearch", "config")
	if _, err := paths.SafePath("/", cfgDir); err != nil {
		return fail(err)
	}
	entries, err := os.ReadDir(cfgDir)
	if err != nil {
		// The unit binds this directory; apptainer refuses a bind whose
		// source is missing, so an unreadable one is fatal here too — and
		// saying so before the start attempt is the whole point.
		return fail(fmt.Errorf("es-seed-config %s: %w", name, err))
	}
	if len(entries) > 0 {
		fmt.Fprintf(stdout, "%s: %s already populated — not seeding\n", name, cfgDir)
		return exitOK
	}
	sif := string(e.SIF)
	if sif == "" {
		return fail(fmt.Errorf("es-seed-config %s: exclusive elasticsearch store has no sif", name))
	}
	if _, err := paths.SafePath("/", sif); err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "%s: seeding %s from %s:/usr/share/elasticsearch/config\n", name, cfgDir, sif)
	if err := esSeedConfig(*apptainerBin, "exec", "--bind", cfgDir+":/__seed", sif,
		"cp", "-R", "/usr/share/elasticsearch/config/.", "/__seed/"); err != nil {
		return fail(fmt.Errorf("es-seed-config %s: %w", name, err))
	}
	return exitOK
}

// loadForRead is the read path's registry load. It never writes, and it
// PRINTS the projection diagnostic on stderr instead of repairing it: a
// reader that rewrote manifest.tsv would truncate a live four-row manifest to
// match a one-tenant registry, and the next apptainer/new-tenant.sh would
// then hand out index 0 — a live tenant's port block — to a new tenant. The
// diagnostic goes to stderr so `--json` stdout stays machine-readable.
func loadForRead(path string) (*registry.Fleet, error) {
	f, diag, err := registry.LoadWithDiagnostics(path)
	if err != nil {
		return nil, err
	}
	if diag.Stale() {
		fmt.Fprintf(stderr, "ragstack-ctl: %v\n", diag.ProjectionStale)
		fmt.Fprintln(stderr, "ragstack-ctl: run `ragstack-ctl registry repair` once you are sure the registry is the side that is right")
	}
	return f, nil
}

func fail(err error) int {
	if err == nil {
		return exitOK
	}
	var ne *strconv.NumError
	if errors.As(err, &ne) {
		fmt.Fprintf(stderr, "ragstack-ctl: bad number: %v\n", err)
		return exitUsage
	}
	fmt.Fprintf(stderr, "ragstack-ctl: %v\n", err)
	return exitError
}

// --------------------------------------------------------------- PR-A reads
//
// adopt / adopt-all / doctor / fleet status / tenant list|show|logs. Every
// one of them reads; the single write in this PR is the registry file named
// by --registry, and only under `--commit`.

// resolveRegistry lets --rag-root move the registry with it: the flag
// default is computed from /rag, so a caller who overrides the root but not
// the registry path means the registry under THAT root.
func resolveRegistry(registryPath, ragRoot string) string {
	if registryPath == paths.NewRoots("/rag", paths.Overrides{}).Registry() && ragRoot != "/rag" {
		return paths.NewRoots(ragRoot, paths.Overrides{}).Registry()
	}
	return registryPath
}

// adoptSpec is one tenant's adoption arguments (also the --spec JSON shape).
type adoptSpec struct {
	Name         string `json:"name"`
	DataDir      string `json:"data_dir"`
	Worktree     string `json:"worktree"`
	ManifestName string `json:"manifest_name,omitempty"`
	UIPort       int    `json:"ui_port,omitempty"`
	// UIMode is static|dev|external; empty keeps the historical inference
	// (dev when ui_port > 0, external when it is 0). `static` is a UI nginx
	// serves from <data_dir>/ui/dist and takes no port.
	UIMode string `json:"ui_mode,omitempty"`
	// ConfirmStores are the store legs to re-verify and confirm on this row
	// (adopt.ConfirmableLegs). Empty leaves every capability false, which is
	// what adoption has always done.
	ConfirmStores []string `json:"confirm_stores,omitempty"`
	// APIBind, when set, REPLACES the recorded api.bind on a --readopt.
	// Absent, the recorded one is kept: `tenant set-bind` takes effect at the
	// tenant's next restart, so between the two the live process still shows
	// the old bind and re-deriving it would write the decision away.
	APIBind string `json:"api_bind,omitempty"`
}

// validateSpecs judges the arguments that can be judged without reading the
// host, so a bad one is a usage error (exit 2) from either verb rather than a
// failed read halfway through a batch.
func validateSpecs(specs []adoptSpec) error {
	for _, s := range specs {
		name := s.Name
		if name == "" {
			name = "(unnamed)"
		}
		if err := adopt.ValidateUIMode(s.UIMode, s.UIPort); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		// A typo in a leg name is a usage error, refused before any host is
		// read — the same courtesy --ui-mode gets.
		if len(s.ConfirmStores) > 0 {
			if err := adopt.ValidateLegs(s.ConfirmStores); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		if b := s.APIBind; b != "" && b != "127.0.0.1" && b != "0.0.0.0" {
			return fmt.Errorf("%s: --api-bind %q is not 127.0.0.1 or 0.0.0.0", name, b)
		}
	}
	return nil
}

// liveSpecs is the coconut fleet as `adopt-all` adopts it: display order
// aside, the batch order is the port-block order the manifest records.
func liveSpecs(ragRoot string) []adoptSpec {
	r := paths.NewRoots(ragRoot, paths.Overrides{})
	d := func(name string) string { return filepath.Join(r.DataDir, name) }
	w := func(name string) string { return filepath.Join(r.ReposDir, name) }
	return []adoptSpec{
		{Name: "lucid-next", DataDir: d("lucid"), Worktree: w("lucid-next"), ManifestName: "lucid", UIPort: 5211},
		{Name: "asm-next", DataDir: d("asm"), Worktree: w("asm-next"), ManifestName: "asm", UIPort: 5212},
		{Name: "dev", DataDir: d("dev"), Worktree: w("dev"), UIPort: 8090},
		{Name: "demo", DataDir: d("demo"), Worktree: w("demo"), UIPort: 5210},
	}
}

// previewResult is what --preview prints: the row that would be written and
// the findings the read raised.
type previewResult struct {
	Tenant   *registry.Tenant `json:"tenant"`
	Findings []model.Finding  `json:"findings"`
}

func cmdAdopt(args []string, registryPath, ragRoot string, jsonOut bool) int {
	fs := flag.NewFlagSet("adopt", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "", "the tenant's data tree (required)")
	worktree := fs.String("worktree", "", "the checkout its API runs from (required)")
	manifestName := fs.String("manifest-name", "", "manifest.tsv row / data-dir basename (default: the name)")
	uiPort := fs.Int("ui-port", 0, "the Vite dev server's port")
	uiMode := fs.String("ui-mode", "", "how the UI is served: static|dev|external (default: dev with --ui-port, external without)")
	preview := fs.Bool("preview", false, "print the row that would be written")
	commit := fs.Bool("commit", false, "write the row to --registry")
	force := fs.Bool("force", false, "commit even when the preview raised error-level findings")
	repair := fs.Bool("repair-projection", false, "rewrite a stale manifest.tsv FROM the registry before committing")
	readopt := fs.Bool("readopt", false, "replace the row of a tenant already in the registry with this preview (keeps adopted_at, desired_boot, "+
		"rollback descriptor, last ops/backup — and, for a row the control plane runs, its owner, supervisor, "+
		"state and handover)")
	var confirmStores multiFlag
	fs.Var(&confirmStores, "confirm-stores",
		"re-verify these EXCLUSIVE store legs from /proc and set capabilities.{stop,snapshot,restore} on them: "+
			"qdrant, elasticsearch, postgres (repeatable or a comma list)")
	apiBind := fs.String("api-bind", "",
		"replace the recorded api.bind on a --readopt (127.0.0.1|0.0.0.0). Absent: the recorded one is KEPT, "+
			"because `tenant set-bind` takes effect at the next restart")
	reg := fs.String("registry", registryPath, "registry.json path")
	root := fs.String("rag-root", ragRoot, "deployment root")

	var name string
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if name == "" {
		fmt.Fprintln(stderr, "usage: ragstack-ctl adopt <name> --data-dir D --worktree W [--manifest-name M] [--ui-mode static|dev|external] [--ui-port P] --preview|--commit")
		return exitUsage
	}
	if *preview == *commit {
		fmt.Fprintln(stderr, "adopt: choose exactly one of --preview and --commit")
		return exitUsage
	}
	spec := adoptSpec{Name: name, DataDir: *dataDir, Worktree: *worktree, ManifestName: *manifestName,
		UIPort: *uiPort, UIMode: *uiMode, ConfirmStores: []string(confirmStores), APIBind: *apiBind}
	if err := validateSpecs([]adoptSpec{spec}); err != nil {
		fmt.Fprintf(stderr, "adopt: %v\n", err)
		return exitUsage
	}
	return runAdopt([]adoptSpec{spec}, resolveRegistry(*reg, *root), *root, *commit, *force, *repair, *readopt, jsonOut)
}

func cmdAdoptAll(args []string, registryPath, ragRoot string, jsonOut bool) int {
	fs := flag.NewFlagSet("adopt-all", flag.ContinueOnError)
	fs.SetOutput(stderr)
	preview := fs.Bool("preview", false, "print the rows that would be written")
	commit := fs.Bool("commit", false, "write the rows to --registry as one generation")
	force := fs.Bool("force", false, "commit even when a preview raised error-level findings")
	repair := fs.Bool("repair-projection", false, "rewrite a stale manifest.tsv FROM the registry before committing")
	readopt := fs.Bool("readopt", false, "replace the row of a tenant already in the registry with this preview (keeps adopted_at, desired_boot, "+
		"rollback descriptor, last ops/backup — and, for a row the control plane runs, its owner, supervisor, "+
		"state and handover)")
	var confirmStores multiFlag
	fs.Var(&confirmStores, "confirm-stores",
		"re-verify these EXCLUSIVE store legs from /proc on EVERY tenant in the batch and set "+
			"capabilities.{stop,snapshot,restore} on them: qdrant, elasticsearch, postgres")
	specFile := fs.String("spec", "", "JSON array of {name,data_dir,worktree,manifest_name,ui_port,ui_mode,confirm_stores} (default: the four live tenants)")
	reg := fs.String("registry", registryPath, "registry.json path")
	root := fs.String("rag-root", ragRoot, "deployment root")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *preview == *commit {
		fmt.Fprintln(stderr, "adopt-all: choose exactly one of --preview and --commit")
		return exitUsage
	}
	specs := liveSpecs(*root)
	if *specFile != "" {
		b, err := os.ReadFile(*specFile)
		if err != nil {
			return fail(err)
		}
		specs = nil
		if err := json.Unmarshal(b, &specs); err != nil {
			return fail(fmt.Errorf("%s: %w", *specFile, err))
		}
	}
	// A batch-wide --confirm-stores applies to every spec that does not name
	// its own legs, so the common case (one list, the whole fleet) is one
	// flag and a --spec file can still be specific.
	if len(confirmStores) > 0 {
		for i := range specs {
			if len(specs[i].ConfirmStores) == 0 {
				specs[i].ConfirmStores = []string(confirmStores)
			}
		}
	}
	if err := validateSpecs(specs); err != nil {
		fmt.Fprintf(stderr, "adopt-all: %v\n", err)
		return exitUsage
	}
	return runAdopt(specs, resolveRegistry(*reg, *root), *root, *commit, *force, *repair, *readopt, jsonOut)
}

// cmdRegistry is the explicit projection-repair verb. It is a verb and not a
// side effect of a read for the reason registry.ErrProjectionStale spells
// out: the repair rewrites manifest.tsv FROM the registry, so a reader that
// did it would truncate a live manifest and hand the next new-tenant.sh a
// port block that is already in use.
//
// `registry validate` is the read-only check of a hand-edited registry (e.g.
// a new stores.qdrant.data_dir): it loads the file exactly as every reader
// does — the published contract, then the cross-row invariants — and writes
// nothing, not even the projection.
func cmdRegistry(args []string, registryPath, ragRoot string) int {
	if len(args) == 0 || (args[0] != "repair" && args[0] != "validate") {
		fmt.Fprintln(stderr, "usage: ragstack-ctl registry repair|validate [--registry PATH]")
		return exitUsage
	}
	if args[0] == "validate" {
		fs := flag.NewFlagSet("registry validate", flag.ContinueOnError)
		fs.SetOutput(stderr)
		reg := fs.String("registry", registryPath, "registry.json path")
		root := fs.String("rag-root", ragRoot, "deployment root")
		if err := fs.Parse(args[1:]); err != nil {
			return exitUsage
		}
		path := resolveRegistry(*reg, *root)
		f, err := registry.LoadNoRepair(path)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "%s: valid (generation %d, %d tenants)\n", path, f.Generation, len(f.Tenants))
		return exitOK
	}
	fs := flag.NewFlagSet("registry repair", flag.ContinueOnError)
	fs.SetOutput(stderr)
	reg := fs.String("registry", registryPath, "registry.json path")
	root := fs.String("rag-root", ragRoot, "deployment root")
	if err := fs.Parse(args[1:]); err != nil {
		return exitUsage
	}
	path := resolveRegistry(*reg, *root)
	f, err := registry.Repair(path)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "repaired %s from %s at generation %d (the generation is unchanged)\n",
		registry.PathsFor(path).Manifest, path, f.Generation)
	return exitOK
}

// runAdopt previews every spec and, with commit, writes them as one registry
// generation. A preview that fails on any tenant does not write anything —
// and neither does one whose findings include an error, unless --force.
func runAdopt(specs []adoptSpec, registryPath, ragRoot string, commit, force, repairProjection, readopt, jsonOut bool) int {
	roots := paths.NewRoots(ragRoot, paths.Overrides{})
	results := make([]previewResult, 0, len(specs))
	rows := make([]*registry.Tenant, 0, len(specs))
	// The registry as it stands. It is what --confirm-stores' "no other row
	// names this store" check reads, and — since 2026-09-17 — what tells each
	// preview whether the tenant is one the CONTROL PLANE runs, so that a
	// `--readopt` of such a row keeps the ownership and supervision a handover
	// decided instead of re-deriving them from probes that cannot see another
	// account's processes.
	//
	// It is loaded UNCONDITIONALLY for that reason: making it conditional on
	// --confirm-stores was fine while the row was only used for a cross-check,
	// and would now mean the protection depended on an unrelated flag. A
	// registry that is not there yet is not an error — the first adoption
	// creates one — so this stays best effort, and a load failure that matters
	// will be raised again by the commit itself.
	current, _ := registry.LoadNoRepair(registryPath)
	for _, s := range specs {
		t, findings, err := adopt.Preview(roots, s.Name, adopt.Options{
			DataDir: s.DataDir, Worktree: s.Worktree,
			ManifestName: s.ManifestName, UIPort: s.UIPort, UIMode: s.UIMode,
			Existing: existingRow(current, s.Name), Readopt: readopt,
		})
		if err != nil {
			// A refusal is a refusal, not a crash: `adopt` on a tenant the ctl
			// already runs exits 3 with the one-line repair, the way every
			// other refused command does.
			if errors.Is(err, adopt.ErrCtlRunsTenant) {
				fmt.Fprintf(stderr, "ragstack-ctl: adopt %s: %v\n", s.Name, err)
				return exitRefused
			}
			return fail(fmt.Errorf("adopt %s: %w", s.Name, err))
		}
		// An explicit bind REPLACES the observed one on the preview row, so
		// `--preview` shows what `--commit` would write. Without the flag the
		// observed value stands here and carryOver puts the recorded one back
		// at commit time (with a drift row), which is the only place that
		// knows what the row said before.
		if spec := s.APIBind; spec != "" {
			t.API.Bind = spec
		}
		// The confirmation runs against the PREVIEW row, before it is printed
		// or committed, so `--preview` shows exactly the capabilities
		// `--commit` would write — the invariant the whole adopt flow rests on.
		if len(s.ConfirmStores) > 0 {
			confirmed, cerr := adopt.ConfirmStores(t, s.ConfirmStores, adopt.ConfirmOptions{
				Fleet: current, Roots: roots,
			})
			findings = append(findings, confirmed...)
			if cerr != nil {
				// Printed with the findings already gathered, then refused:
				// an operator has to see WHICH legs passed before the one that
				// did not.
				results = append(results, previewResult{Tenant: t, Findings: findings})
				for _, r := range results {
					printPreview(r)
				}
				fmt.Fprintf(stderr, "\nragstack-ctl: %v\n", cerr)
				return exitRefused
			}
		}
		results = append(results, previewResult{Tenant: t, Findings: findings})
		rows = append(rows, t)
	}
	printResults := func() int {
		if !jsonOut {
			for _, r := range results {
				printPreview(r)
			}
			return exitOK
		}
		return encode(results)
	}
	if code := printResults(); code != exitOK {
		return code
	}

	if !commit {
		return exitOK
	}
	// An error-level finding is the preview saying this row does not
	// describe something the ctl can safely operate — a store URL it refuses
	// to dial, an API port it cannot attribute. Writing it anyway put a row
	// in the registry that every later op would then refuse to act on, and
	// did it silently: the findings scrolled past above the "committed" line.
	if blockers := errorFindings(results); len(blockers) > 0 && !force {
		fmt.Fprintf(stderr, "\nragstack-ctl: refusing to commit — %d error-level finding(s):\n", len(blockers))
		for _, f := range blockers {
			fmt.Fprintf(stderr, "  error %-32s %-11s %s\n", f.Code, string(f.Tenant), f.Detail)
		}
		fmt.Fprintln(stderr, "fix them, or pass --force to record the row as it stands")
		return exitRefused
	}
	if err := adopt.CommitAll(registryPath, rows, adopt.CommitOptions{
		Roots: roots, UpdatedBy: fmt.Sprintf("local:%d", os.Getuid()),
		RepairProjection: repairProjection, Readopt: readopt,
		// What this invocation is DECIDING, as opposed to re-deriving. A field
		// nobody named is carried over from the existing row on a --readopt,
		// so an A5 re-adoption cannot revert what A2 and A4 wrote.
		Overrides: overridesOf(specs),
	}); err != nil {
		fmt.Fprintf(stderr, "ragstack-ctl: %v\n", err)
		return exitRefused
	}
	fmt.Fprintf(stdout, "\ncommitted %d tenant(s) to %s (+ manifest.tsv beside it)\n", len(rows), registryPath)
	return exitOK
}

// overridesOf is what the batch decided explicitly.
//
// Batch-wide rather than per-row because CommitAll writes one generation from
// one set of options; every verb that can name these flags (`adopt`,
// `adopt-all`) applies them to the whole batch, so a per-row distinction would
// be a shape no caller can produce.
func overridesOf(specs []adoptSpec) adopt.Overrides {
	var o adopt.Overrides
	for _, s := range specs {
		if s.UIMode != "" || s.UIPort != 0 {
			o.UI = true
		}
		if s.APIBind != "" {
			o.Bind = true
		}
		// Per leg, not per call: a confirmation names the legs it verified, and
		// a leg nobody named keeps whatever the row already said about it.
		o.ConfirmedLegs = append(o.ConfirmedLegs, s.ConfirmStores...)
	}
	return o
}

// existingRow is the registry row a preview would replace, or nil. A registry
// that could not be loaded is not the same as one that has no such row, but
// both leave the preview with nothing to carry, so both answer nil — and the
// commit, which loads the file again under the locks, is where a load failure
// becomes a refusal.
func existingRow(f *registry.Fleet, name string) *registry.Tenant {
	if f == nil {
		return nil
	}
	return f.Tenants[name]
}

// errorFindings collects every error-level finding across a batch preview.
func errorFindings(results []previewResult) []model.Finding {
	var out []model.Finding
	for _, r := range results {
		for _, f := range r.Findings {
			if f.Level == model.LevelError {
				out = append(out, f)
			}
		}
	}
	return out
}

func printPreview(r previewResult) {
	t := r.Tenant
	fmt.Fprintf(stdout, "== %s (manifest %s, index %d, base %d)\n", t.Name, t.ManifestName, t.Ports.Index, t.Ports.Base)
	fmt.Fprintf(stdout, "   data_dir   %s\n", t.DataDir)
	fmt.Fprintf(stdout, "   worktree   %s  code %s\n", t.Worktree, t.Code.Tag)
	fmt.Fprintf(stdout, "   state      %s / owner %s / supervisor %s / env_layout %s\n", t.State, t.Owner, t.Supervisor, t.EnvLayout)
	fmt.Fprintf(stdout, "   qdrant     %-10s %s\n", t.Stores.Qdrant.Ownership, t.Stores.Qdrant.URL)
	fmt.Fprintf(stdout, "   es         %-10s %s heap %s (provision %s)\n",
		t.Stores.Elasticsearch.Ownership, t.Stores.Elasticsearch.URL,
		orNone(string(t.Stores.Elasticsearch.Heap)), orNone(string(t.Stores.Elasticsearch.ProvisionHeap)))
	if t.Stores.Neo4j.URL != "" {
		fmt.Fprintf(stdout, "   neo4j      external   %s\n", t.Stores.Neo4j.URL)
	}
	// The relational store is printed for every tenant, sqlite included: "no
	// server" is the answer to a question an operator reading an adoption
	// preview is asking, and a missing line reads as "not checked".
	switch pg := t.Stores.Postgres; pg.Kind {
	case registry.PostgresKindSQLite:
		fmt.Fprintf(stdout, "   postgres   %-10s sqlite (files under %s/state)\n", pg.Ownership, t.DataDir)
	case registry.PostgresKindLocal:
		fmt.Fprintf(stdout, "   postgres   %-10s %s instance %s data %s\n", pg.Ownership, pg.URL, pg.Instance, pg.DataDir)
	default:
		fmt.Fprintf(stdout, "   postgres   %-10s %s\n", pg.Ownership, pg.URL)
	}
	fmt.Fprintf(stdout, "   settings %d · secret_refs %d · keys %d · admins %d · external_refs %d · unmanaged %d · drift %d\n",
		len(t.Settings), len(t.SecretRefs), len(t.Keys), t.Identity.AdminSubjectsCount,
		len(t.ExternalRefs), len(t.UnmanagedFiles), len(t.Drift))
	counts := map[string]int{}
	for _, f := range r.Findings {
		counts[string(f.Level)+" "+f.Code]++
	}
	for _, k := range sortedKeys(counts) {
		fmt.Fprintf(stdout, "   finding    %-6s %s\n", fmt.Sprintf("×%d", counts[k]), k)
	}
	fmt.Fprintln(stdout)
}

func cmdDoctor(args []string, registryPath, ragRoot string, jsonOut bool) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	op := fs.String("op", "", "scope the run to one operation's preconditions")
	dest := fs.String("destination", "", "for --op handover: the supervisor the tenant would move ONTO "+
		"(instance|systemd; default: the row's own when it is not `manual`, else $CTL_DEFAULT_SUPERVISOR)")
	reg := fs.String("registry", registryPath, "registry.json path")
	root := fs.String("rag-root", ragRoot, "deployment root")
	asJSON := fs.Bool("json", jsonOut, "machine-readable output")

	var tenant string
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		tenant, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	// An op nobody wrote a precondition row for disables the gate entirely
	// (RedCodes returns nil for an unknown key), so `--op strat` bought a
	// green run with no preconditions at all instead of a typo report.
	if *op != "" && !doctor.KnownOp(*op) {
		fmt.Fprintf(stderr, "ragstack-ctl doctor: unknown --op %q\nknown ops: %s\n", *op, strings.Join(doctor.Ops(), " "))
		return exitUsage
	}
	roots := paths.NewRoots(*root, paths.Overrides{})
	registryPath = resolveRegistry(*reg, *root)
	f, err := loadForRead(registryPath)
	if err != nil {
		return fail(err)
	}
	if tenant != "" {
		if _, ok := f.Tenants[tenant]; !ok {
			return fail(fmt.Errorf("tenant %q is not in %s", tenant, registryPath))
		}
	}
	// A handover's preconditions depend on WHERE the tenant is going, and the
	// two lists differ by five findings (doctor/preconditions.go). PR-E1 added
	// the option and no way to reach it, so `doctor --op handover` always
	// answered for the default destination — which is right on this host and
	// silently wrong on one where somebody had installed the systemd path.
	destination, code := handoverDestination(*dest, *op, tenant, f)
	if code != exitOK {
		return code
	}
	// The SAME options the daemon builds its doctor with (api/engine.go), so
	// that `ragstack-ctl doctor --op X` answers what the engine's own gate
	// will answer. They were not the same before: the CLI passed no host
	// facts, no ctl user, no sudoers group and no external store ports, so an
	// operator could read a green run here and be refused by a red one there,
	// with no way to see which finding had done it.
	resp := doctor.Run(context.Background(), roots, f, doctor.Options{
		Tenant: tenant, Op: *op, Destination: destination,
		Host:               hostfacts.NewReal(roots),
		RegistryPath:       registryPath,
		CtlUser:            fleet.DefaultCtlUser,
		CtlUID:             ctlUID(doctor.DefaultCtlUser),
		CtlGID:             hostfacts.PrimaryGIDOf(doctor.DefaultCtlUser),
		SudoersGroup:       fleet.DefaultSudoersGroup,
		ExternalStorePorts: hostfacts.DefaultExternalStorePorts,
	})
	if destination != "" {
		fmt.Fprintf(stderr, "ragstack-ctl doctor: handover preconditions for destination %q\n", destination)
	}
	if *asJSON {
		if code := encode(resp); code != exitOK {
			return code
		}
	} else {
		for _, fnd := range resp.Findings {
			scope := string(fnd.Tenant)
			if scope == "" {
				scope = "host"
			}
			fmt.Fprintf(stdout, "%-5s %-32s %-11s %s\n", fnd.Level, fnd.Code, scope, fnd.Detail)
		}
		fmt.Fprintf(stdout, "\nstatus %s · %d finding(s) · %s\n", resp.Status, len(resp.Findings), resp.Hash)
	}
	if resp.Status == model.StatusRed {
		return exitRefused
	}
	return exitOK
}

// handoverDestination resolves `doctor --destination`.
//
// Explicit wins. Otherwise the TENANT'S OWN supervisor, when it names one the
// ctl can hand over to — a row that already says `instance` is a row whose
// handover lands on `instance` — and otherwise CTL_DEFAULT_SUPERVISOR, which
// is the deployment's answer to "where does a tenant go". `manual` is never a
// destination: it is where a tenant comes FROM.
//
// It answers "" for every op but `handover`, which is what doctor.Options
// takes as "not applicable"; the option is ignored there anyway, and passing a
// value would put a meaningless word in the run's scope.
func handoverDestination(flagValue, op, tenant string, f *registry.Fleet) (string, int) {
	if flagValue != "" && flagValue != doctor.SupervisorInstance && flagValue != doctor.SupervisorSystemd {
		fmt.Fprintf(stderr, "ragstack-ctl doctor: --destination %q is not %s or %s (a handover moves a tenant ONTO "+
			"one of those; `manual` is where it comes from)\n", flagValue, doctor.SupervisorInstance,
			doctor.SupervisorSystemd)
		return "", exitUsage
	}
	if op != "handover" {
		if flagValue != "" {
			fmt.Fprintf(stderr, "ragstack-ctl doctor: --destination only means something with --op handover; "+
				"it is ignored for --op %q\n", op)
		}
		return "", exitOK
	}
	if flagValue != "" {
		return flagValue, exitOK
	}
	if t, ok := f.Tenants[tenant]; ok && t != nil && t.Supervisor != "manual" && t.Supervisor != "" {
		return t.Supervisor, exitOK
	}
	if d := strings.TrimSpace(os.Getenv("CTL_DEFAULT_SUPERVISOR")); d == doctor.SupervisorSystemd ||
		d == doctor.SupervisorInstance {
		return d, exitOK
	}
	return doctor.DefaultHandoverDestination, exitOK
}

func cmdFleet(args []string, registryPath, ragRoot string, jsonOut bool) int {
	if len(args) > 0 && args[0] == "artifact" {
		return cmdFleetArtifact(args[1:], registryPath, ragRoot, jsonOut)
	}
	if len(args) > 0 && args[0] == "image" {
		return cmdFleetImage(args[1:], registryPath, ragRoot, jsonOut)
	}
	if len(args) > 0 && args[0] == "grant" {
		return cmdFleetGrant(args[1:], ragRoot, jsonOut)
	}
	if len(args) > 0 && args[0] == "backup-identity" {
		return cmdFleetBackupIdentity(args[1:], ragRoot)
	}
	// The three fleet-wide lifecycle commands (PR-D2). They are CLI-only and
	// submit one ordinary tenant job each — see cmd/ragstack-ctl/fleetops.go.
	if len(args) > 0 && (args[0] == "start" || args[0] == "stop" || args[0] == "enable-boot") {
		return cmdFleetOps(args[0], args[1:], registryPath, ragRoot, jsonOut)
	}
	if len(args) == 0 || args[0] != "status" {
		fmt.Fprintln(stderr, "usage: ragstack-ctl fleet status [--json]")
		fmt.Fprintln(stderr, "       ragstack-ctl fleet artifact prepare|list …")
		fmt.Fprintln(stderr, "       ragstack-ctl fleet image prepare|list …")
		fmt.Fprintln(stderr, "       ragstack-ctl fleet grant --user NAME [--dry-run] …")
		fmt.Fprintln(stderr, "       ragstack-ctl fleet start|stop --all [--direct]")
		fmt.Fprintln(stderr, "       ragstack-ctl fleet enable-boot --cron|--no-cron [--dry-run]")
		fmt.Fprintln(stderr, "       ragstack-ctl fleet backup-identity init [--dry-run]")
		return exitUsage
	}
	fs := flag.NewFlagSet("fleet status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	reg := fs.String("registry", registryPath, "registry.json path")
	root := fs.String("rag-root", ragRoot, "deployment root")
	asJSON := fs.Bool("json", jsonOut, "machine-readable output")
	if err := fs.Parse(args[1:]); err != nil {
		return exitUsage
	}
	roots := paths.NewRoots(*root, paths.Overrides{})
	f, err := loadForRead(resolveRegistry(*reg, *root))
	if err != nil {
		return fail(err)
	}
	resp := fleet.Build(context.Background(), roots, f, fleet.Probes{})
	if *asJSON {
		return encode(resp)
	}
	h := resp.Host
	fmt.Fprintf(stdout, "host: %.1f GiB free · linger %v · ctl unit active %v · vm.max_map_count %d · %s [%s]\n\n",
		float64(h.DiskFreeBytes)/(1<<30), h.Linger, h.CtlUnitActive, h.VMMaxMapCount,
		doctor.DefaultSudoersGroup, strings.Join(h.SudoersGroup, " "))
	fmt.Fprintf(stdout, "%-12s %-8s %-9s %-10s %-9s %-22s %-6s %-11s %-8s %s\n",
		"TENANT", "STATE", "OWNER", "STORES", "API", "HEALTH api/qdrant/es", "DRIFT", "DISK", "MODE", "IMAGE")
	for _, r := range resp.Tenants {
		fmt.Fprintf(stdout, "%-12s %-8s %-9s %-10s %-9d %-22s %-6d %-11s %-8s %s\n",
			r.Name, r.State, r.Owner, r.StoresMode, r.Ports.API,
			fmt.Sprintf("%s/%s/%s", r.Health.API, r.Health.Qdrant, r.Health.ES),
			r.DriftCount, fmt.Sprintf("%.1f GiB", float64(r.DiskBytes)/(1<<30)),
			orNone(r.APIMode), orNone(string(r.ServerImage)))
	}
	return exitOK
}

func cmdTenant(args []string, registryPath, ragRoot string, jsonOut bool) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: ragstack-ctl tenant list|show <name>|logs <name> --file api|qdrant|es|es-out|es-err|ui [--lines N]")
		fmt.Fprintln(stderr, "       ragstack-ctl tenant create <name> --artifact ID [options]")
		fmt.Fprintln(stderr, "       ragstack-ctl tenant start|stop|restart|backup|restore|decommission|purge|update-code <name> [op args]")
		fmt.Fprintln(stderr, "       ragstack-ctl tenant rebase-worktree <name> [--mirror DIR] [--dry-run] [--include-dev-ui]")
		fmt.Fprintln(stderr, "       ragstack-ctl tenant set-ui-mode <name> static|external [--ui-port P]")
		fmt.Fprintln(stderr, "       ragstack-ctl tenant set-bind <name> 127.0.0.1|0.0.0.0")
		fmt.Fprintln(stderr, "       ragstack-ctl tenant set-supervisor <name> manual|instance [--desired-boot enabled|disabled]")
		fmt.Fprintln(stderr, "       ragstack-ctl tenant set-store-dir <name> --store qdrant (--dir ABS_PATH | --clear) [--direct] [--dry-run]")
		fmt.Fprintln(stderr, "       ragstack-ctl tenant set-store-bind <name> loopback|all [--dry-run]")
		fmt.Fprintln(stderr, "       ragstack-ctl tenant handover <name> --release|--take --token T|--commit|--abandon")
		return exitUsage
	}
	// The operation verbs take the op envelope (--dry-run/--yes/--wait/…) and
	// a different flag set from the three reads, so they are their own
	// command rather than more cases in the switch below. Splitting here
	// keeps `tenant list|show|logs` byte-for-byte what it was.
	// `create` is an op too, but its args are create_request.json's CreateArgs
	// rather than x-ctl-op-args[verb] and its route is POST /v1/tenants, so it
	// has its own builder.
	if args[0] == "create" {
		return cmdTenantCreate(args[1:], registryPath, ragRoot, jsonOut)
	}
	// rebase-worktree is a local, direct-only action (no op envelope, no job,
	// no daemon route): it renames directories the worktree's OWNER account
	// can rename, which is not necessarily the ctl account a job runs as
	// until PR-E's handover. See rebase.go.
	if args[0] == "rebase-worktree" {
		return cmdTenantRebaseWorktree(args[1:], registryPath, ragRoot)
	}
	// The PR-E preparation ops. They ARE jobs (submitOp), but CLI-only ones:
	// the daemon has no route for either, so --direct is implied and --server
	// is refused. See prepare.go.
	switch args[0] {
	case "set-ui-mode":
		return cmdTenantSetUIMode(args[1:], registryPath, ragRoot, jsonOut)
	case "set-bind":
		return cmdTenantSetBind(args[1:], registryPath, ragRoot, jsonOut)
	case "set-supervisor":
		return cmdTenantSetSupervisor(args[1:], registryPath, ragRoot, jsonOut)
	case "set-store-dir":
		return cmdTenantSetStoreDir(args[1:], registryPath, ragRoot, jsonOut)
	case "set-store-bind":
		return cmdTenantSetStoreBind(args[1:], registryPath, ragRoot, jsonOut)
	case "handover":
		// A handover is the one verb whose phases run as two different
		// accounts; the command is in handover.go with the protocol it drives.
		return cmdTenantHandover(args[1:], registryPath, ragRoot, jsonOut)
	}
	if tenantOpVerbs[args[0]] {
		return cmdTenantOp(args[0], args[1:], registryPath, ragRoot, jsonOut)
	}
	verb, args := args[0], args[1:]
	var name string
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		name, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("tenant "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	reg := fs.String("registry", registryPath, "registry.json path")
	root := fs.String("rag-root", ragRoot, "deployment root")
	asJSON := fs.Bool("json", jsonOut, "machine-readable output")
	file := fs.String("file", "api", "api|qdrant|es|es-out|es-err|ui (es-out/es-err: the elasticsearch instance's "+
		"own stdout/stderr, where ES logs why it exited)")
	lines := fs.Int("lines", 200, "how many lines to tail (max 2000)")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	roots := paths.NewRoots(*root, paths.Overrides{})
	f, err := loadForRead(resolveRegistry(*reg, *root))
	if err != nil {
		return fail(err)
	}
	lookup := func() (*registry.Tenant, int) {
		if name == "" {
			fmt.Fprintf(stderr, "usage: ragstack-ctl tenant %s <name>\n", verb)
			return nil, exitUsage
		}
		t, ok := f.Tenants[name]
		if !ok {
			fmt.Fprintf(stderr, "ragstack-ctl: tenant %q is not in the registry\n", name)
			return nil, exitError
		}
		return t, exitOK
	}

	switch verb {
	case "list":
		view := fleet.TenantsView(context.Background(), roots, f, fleet.Probes{}, true)
		if *asJSON {
			return encode(view)
		}
		fmt.Fprintf(stdout, "%-12s %-8s %-10s %-9s %-7s %s\n", "TENANT", "STATE", "STORES", "API", "UI", "CODE")
		for _, row := range view.Tenants {
			s := row.Summary
			fmt.Fprintf(stdout, "%-12s %-8s %-10s %-9d %-7v %s\n", s.Name, s.State, s.StoresMode, s.Ports.API, row.Status.Listening.UI, s.CodeTag)
		}
		return exitOK
	case "show":
		t, code := lookup()
		if t == nil {
			return code
		}
		view := fleet.TenantView(context.Background(), roots, t, fleet.Probes{}, true)
		if *asJSON {
			return encode(view)
		}
		s := view.Summary
		fmt.Fprintf(stdout, "%s (manifest %s) %s · owner %s · supervisor %s · code %s\n", s.Name, s.ManifestName, s.State, s.Owner, s.Supervisor, s.CodeTag)
		fmt.Fprintf(stdout, "api mode %s · server image %s\n", orNone(s.APIMode), orNone(string(s.ServerImage)))
		fmt.Fprintf(stdout, "ports api %d · qdrant %d · es %d   stores %s\n", s.Ports.API, s.Ports.QdrantHTTP, s.Ports.ESHTTP, s.StoresMode)
		fmt.Fprintf(stdout, "health api %s · qdrant %s · es %s · deep %s\n", s.Health.API, s.Health.Qdrant, s.Health.ES, s.Health.Deep)
		fmt.Fprintf(stdout, "api pid %v owner %v · listening api=%v qdrant=%v es=%v ui=%v\n",
			view.Status.APIPid, view.Status.APIPidOwner, view.Status.Listening.API,
			view.Status.Listening.QdrantHTTP, view.Status.Listening.ESHTTP, view.Status.Listening.UI)
		for _, svc := range view.Units.Services {
			fmt.Fprintf(stdout, "  %-7s %-28s %s\n", svc.Kind, svc.Name, svc.ActiveState)
		}
		for _, d := range view.Drift {
			fmt.Fprintf(stdout, "  drift %-10s %s: %s != %s\n", d.Code, d.Field, d.Expected, d.Actual)
		}
		return exitOK
	case "logs":
		t, code := lookup()
		if t == nil {
			return code
		}
		resp, err := logs.Read(roots, t, model.LogFile(*file), *lines)
		if err != nil {
			return fail(err)
		}
		if *asJSON {
			return encode(resp)
		}
		for _, l := range resp.Lines {
			fmt.Fprintln(stdout, l)
		}
		if resp.Truncated {
			fmt.Fprintf(stderr, "(truncated: %d of the last %d lines, redacted)\n", resp.Returned, resp.Requested)
		}
		return exitOK
	default:
		fmt.Fprintf(stderr, "ragstack-ctl tenant: unknown verb %q\n", verb)
		return exitUsage
	}
}

func encode(v any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fail(err)
	}
	return exitOK
}

// ctlUID resolves the service account's uid for the drop-in and runtime-dir
// checks; 0 (skip those checks) when the account does not exist here. The
// lookup goes through hostfacts, which falls back to getent — the static
// binary cannot see an LDAP account through Go's own /etc/passwd reader.
func ctlUID(username string) int {
	if uid := hostfacts.LookupUID(username); uid > 0 {
		return uid
	}
	return 0
}

func orNone(v string) string {
	if v == "" {
		return "-"
	}
	return v
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// --------------------------------------------------------------- wait-ready
//
// `ExecStartPre=%[12]s wait-ready %[1]s --timeout %[13]d` is baked into every
// rendered api unit (render/units.go), so this verb is not optional: without
// it every api unit on the host fails its start with "exit 2 usage" and a
// tenant whose stores are still opening its segments starts anyway and 500s.

// target is one readiness probe of `wait-ready`: a store URL and the name an
// operator reads in the log line.
type target struct{ kind, url string }

// waitPoll is how long to wait between attempts. The stores it waits for take
// tens of seconds to open their data; polling faster only adds load.
const waitPoll = 2 * time.Second

// cmdWaitReady blocks until every store this tenant OWNS answers a readiness
// probe, or the timeout expires.
//
// Only exclusive stores are waited for: a shared qdrant or elasticsearch
// belongs to the host, not to this tenant, and a tenant unit must never sit
// in ExecStartPre because somebody else's store is down.
//
// exit 0 ready · 1 not ready (timeout, or a URL the ctl refuses to dial) ·
// 2 usage.
func cmdWaitReady(args []string, registryPath, ragRoot string) int {
	fs := flag.NewFlagSet("wait-ready", flag.ContinueOnError)
	fs.SetOutput(stderr)
	timeout := fs.Int("timeout", 180, "seconds to wait for the tenant's own stores")
	reg := fs.String("registry", registryPath, "registry.json path")
	root := fs.String("rag-root", ragRoot, "deployment root")

	var name string
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if name == "" {
		fmt.Fprintln(stderr, "usage: ragstack-ctl wait-ready <name> [--timeout S]")
		return exitUsage
	}
	if *timeout <= 0 {
		fmt.Fprintln(stderr, "wait-ready: --timeout must be positive")
		return exitUsage
	}
	f, err := registry.LoadNoRepair(resolveRegistry(*reg, *root))
	if err != nil {
		return fail(err)
	}
	t, ok := f.Tenants[name]
	if !ok {
		fmt.Fprintf(stderr, "ragstack-ctl: tenant %q is not in the registry\n", name)
		return exitError
	}

	var targets []target
	if q := t.Stores.Qdrant; q.Ownership == registry.OwnershipExclusive && q.URL != "" {
		targets = append(targets, target{"qdrant", strings.TrimSuffix(q.URL, "/") + "/collections"})
	}
	if e := t.Stores.Elasticsearch; e.Ownership == registry.OwnershipExclusive && e.URL != "" {
		// wait_for_status does the yellow|green test server-side: a 200 IS
		// "yellow or better", anything else (408 included) is "not yet".
		targets = append(targets, target{"elasticsearch",
			strings.TrimSuffix(e.URL, "/") + "/_cluster/health?wait_for_status=yellow&timeout=1s"})
	}
	// The tenant's OWN postgres, when it has one. A TCP connect, not a
	// pg_isready: the socket auth pg_isready would use is INSIDE the container,
	// and this runs as the api unit's ExecStartPre, before the API exists. "The
	// port accepts a connection" is the strongest thing an outside observer can
	// honestly assert, and it is enough — the unit that binds it is the one the
	// ctl started.
	pgPort := 0
	if pg := t.Stores.Postgres; pg.Kind == registry.PostgresKindLocal {
		pgPort = int(pg.Port)
		if pgPort == 0 {
			pgPort = t.Ports.PG
		}
	}
	if len(targets) == 0 && pgPort == 0 {
		fmt.Fprintf(stdout, "%s: no exclusively-owned store to wait for\n", name)
		return exitOK
	}
	// The same gate every other probe goes through: a URL hostfacts refuses
	// is never dialled, here or anywhere else.
	for _, tg := range targets {
		if ok, reason := hostfacts.AllowedStoreURL(tg.url, t.Ports, hostfacts.DefaultExternalStorePorts); !ok {
			fmt.Fprintf(stderr, "ragstack-ctl wait-ready: %s url is not one the ctl may probe: %s\n", tg.kind, reason)
			return exitError
		}
	}

	deadline := time.Now().Add(time.Duration(*timeout) * time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	prober := hostfacts.NewProber()
	pending := targets
	pgPending := pgPort != 0
	for {
		var next []target
		for _, tg := range pending {
			code, err := prober.Probe(ctx, tg.url)
			if err == nil && code >= 200 && code < 300 {
				fmt.Fprintf(stdout, "%s: %s ready\n", name, tg.kind)
				continue
			}
			next = append(next, tg)
		}
		pending = next
		if pgPending && tcpAccepts(ctx, pgPort) {
			fmt.Fprintf(stdout, "%s: postgres ready\n", name)
			pgPending = false
		}
		if len(pending) == 0 && !pgPending {
			return exitOK
		}
		if time.Now().After(deadline) || time.Until(deadline) <= 0 {
			return waitReadyTimedOut(name, pending, pgPending, *timeout)
		}
		select {
		case <-ctx.Done():
			return waitReadyTimedOut(name, pending, pgPending, *timeout)
		case <-time.After(waitPoll):
		}
	}
}

// tcpAccepts reports whether something is listening on a loopback port. It
// dials and hangs up: the postgres unit's readiness is "the server bound its
// port", and anything more would need a credential this process does not have.
func tcpAccepts(ctx context.Context, port int) bool {
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// waitReadyTimedOut names every leg that never answered.
func waitReadyTimedOut(name string, pending []target, pgPending bool, timeout int) int {
	for _, tg := range pending {
		fmt.Fprintf(stderr, "ragstack-ctl wait-ready: %s: %s did not become ready within %ds\n", name, tg.kind, timeout)
	}
	if pgPending {
		fmt.Fprintf(stderr, "ragstack-ctl wait-ready: %s: postgres did not become ready within %ds\n", name, timeout)
	}
	return exitError
}
