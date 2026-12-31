package doctor

// The stable finding vocabulary. A code never changes meaning: it is what an
// operator greps for, what preconditions.go keys its op table on, and what
// `--force-with-doctor-diff` pins through the run hash. Adding a code is
// additive; renaming one is a breaking change to every runbook that quotes it.
//
// Each constant carries the condition that raises it and the level it is
// raised at when nothing narrows it further (an op's preconditions can only
// RAISE a warn to an error for that op, never lower an error).
const (
	// RegistryManifestMismatch: manifest.tsv disagrees with the registry on a
	// tenant's index or base port. The projection is derived, so this means
	// someone hand-edited it or a write was interrupted. Error.
	RegistryManifestMismatch = "registry_manifest_mismatch"

	// ManifestUnknownRow: manifest.tsv names a tenant the registry does not
	// know. Adoption is incomplete (or a row was added by hand); the port
	// block it claims is not protected by the registry's allocator. Error.
	ManifestUnknownRow = "manifest_unknown_row"

	// PortOwnerMismatch: the process listening on the tenant's API port runs
	// as a different account than registry `owner`. Every start/stop decision
	// downstream assumes the owner, so this blocks mutations. Error.
	//
	// Raised only when the owner IS readable and differs, or when it is
	// unreadable but the registry owner IS the ctl's own account (in which
	// case the ctl's failure to attribute its own listener is itself the
	// defect). An unreadable owner on a pre-handover tenant is
	// port_owner_unverifiable instead — see there.
	PortOwnerMismatch = "port_owner_mismatch"

	// PortOwnerUnverifiable: the tenant's API port is held by a process whose
	// owner this account cannot read (/proc/<pid>/fd is not readable across
	// accounts) AND the registry owner is not the ctl's own account. This is
	// not a mismatch — there is no readable owner to compare — it is the
	// pre-handover shape every tenant is in until PR-E, the same class as
	// secrets_unreadable_by_ctl one directory over. Info, not error.
	PortOwnerUnverifiable = "port_owner_unverifiable"

	// PortNotListening: the registry says `state: active` but nothing listens
	// on the API port — a crashed tenant. WARN, because this is precisely the
	// state `start` and `restart` exist to leave, and an unconditional error
	// refused them. preconditions.go tolerates it for those two (and `stop`,
	// the other half of the repair) and raises it for the ops that must not
	// act on a tenant whose live state contradicts the registry.
	PortNotListening = "port_not_listening"

	// UnexpectedListener: something listens on a port inside a tenant's block
	// that the registry says is unused. A second, unmanaged process on a
	// tenant's block is how two stores end up on one data dir. Warn.
	UnexpectedListener = "unexpected_listener"

	// GatewayMapMismatch: the generated (or hand-written) nginx tenant map
	// points a tenant's route at a port the registry does not allocate to it.
	// Error: traffic reaches the wrong tenant.
	GatewayMapMismatch = "gateway_map_mismatch"

	// EnvNotSystemdParsable: tenant.env or secrets.env — the unit loads
	// BOTH — violates the grammar systemd's
	// EnvironmentFile= accepts (inline comments, duplicate keys, …). Error
	// for a systemd-supervised tenant — the unit would load wrong values —
	// and warn for a manual one, where the shell still sources it correctly.
	EnvNotSystemdParsable = "env_not_systemd_parsable"

	// WorktreeGitdirUnreadable: `git describe` / the .git pointer cannot be
	// read from this account. Expected for svcbvbrc before handover, so warn.
	WorktreeGitdirUnreadable = "worktree_gitdir_unreadable"

	// SecretsUnreadableByCtl: a secret-class env file of the tenant
	// (secrets.env, tenant.env, provision.env, or a historical copy of one
	// beside them) cannot be read by the account the ctl runs as, while the
	// registry records a different `owner`. The pre-handover shape of
	// worktree_gitdir_unreadable, one directory over — and INFO rather than
	// warn, because it is the DESIGNED state until PR-E, not a defect.
	//
	// It is reported rather than left implicit because it is the reason
	// GET /v1/tenants/<t>/logs answers 409 `refused`: those values seed the
	// log redactor, and the ctl returns no log line it could not redact.
	SecretsUnreadableByCtl = "secrets_unreadable_by_ctl"

	// WorktreeOutsideMirror: the worktree's gitdir is neither in the bare
	// mirror nor in a prepared artifact — the running code is not traceable
	// to a reviewed tag. Warn until PR-E moves tenants onto artifacts.
	WorktreeOutsideMirror = "worktree_outside_mirror"

	// ImportRagstackOutsideWorktree: `python -c 'import ragstack'` under the
	// unit's PYTHONPATH resolves outside the tenant's worktree, so the
	// running code is not the code the registry records. Warn.
	ImportRagstackOutsideWorktree = "import_ragstack_outside_worktree"

	// WritableByOthers: a path the ctl trusts (its binary, a unit file, a
	// SIF, a tenant data dir, secrets.env) is writable by other or by a group
	// that is not ragops. Error: anyone in that set can replace what the ctl
	// executes.
	WritableByOthers = "writable_by_others"

	// ACLGrantsOthers: a path the ctl trusts carries a named POSIX ACL entry
	// giving WRITE to somebody who is neither the ctl account nor the path's
	// own owner — a named user, or any named group at all. Error, and the
	// same error writable_by_others is, for the same reason: mode 0750 says
	// nothing about a named ACL entry, so without this check `fleet grant`
	// would open a hole the permission table cannot see.
	//
	// A named GROUP is always reported, whichever group it is: the grant the
	// ctl writes never creates one, and on this host the only group anyone
	// would reach for is the 1869-member `cels` — which is exactly what the
	// ACL scheme exists to avoid.
	ACLGrantsOthers = "acl_grants_others"

	// ACLGrantPresent: the ctl account holds rwx on a managed root through a
	// named ACL entry — the deliberate result of `fleet grant --user
	// svcbvbrc`. Info, listing the roots, so a review sees the interim
	// arrangement stated rather than having to infer it from a mode line.
	ACLGrantPresent = "acl_grant_present"

	// CtlAccountNoAccess: the account the daemon runs as neither OWNS a
	// managed root nor holds rwx on it through an ACL. Every op that writes
	// under that root fails partway with EACCES instead, so this is a warn on
	// its own and an error for create, backup and restore (preconditions.go).
	// The repair is `fleet grant`, run by the owner — not by the ctl.
	CtlAccountNoAccess = "ctl_account_no_access"

	// BootCronMissing: the account has no user manager to bring tenants back
	// (linger_missing) AND the ctl has no record of a `@reboot` crontab line
	// either, so nothing on this host starts a tenant after a reboot. Warn.
	//
	// The evidence is <CtlStateDir>/boot.json, which `fleet enable-boot
	// --cron` writes. The doctor deliberately does NOT run `crontab -l`: a
	// diagnostic that shells out to read another account's boot configuration
	// is a diagnostic that fails differently on every host, and the ctl
	// already knows what it installed. The cost is stated: a line an operator
	// added by hand is invisible here, and `fleet enable-boot --cron` is what
	// makes it visible.
	BootCronMissing = "boot_cron_missing"

	// BootCronPresent: the ctl recorded a `@reboot` crontab line for this
	// deployment (<CtlStateDir>/boot.json). Info, quoting the line, so a
	// review sees the interim boot hook stated rather than inferred.
	BootCronPresent = "boot_cron_present"

	// LingerMissing: /var/lib/systemd/linger/<ctl user> is absent, so the
	// user manager dies at logout and nothing starts at boot. Warn (error for
	// the ops that depend on boot persistence).
	LingerMissing = "linger_missing"

	// UserDropInMissing: /etc/systemd/system/user@<uid>.service.d does not
	// declare SYSTEMD_UNIT_PATH and RequiresMountsFor=/rag, so units load
	// from the NFS home and may start before /rag is mounted. Warn.
	UserDropInMissing = "user_dropin_missing"

	// RuntimeDirMissing: /run/user/<uid> is absent — there is no user bus to
	// talk to. Warn.
	RuntimeDirMissing = "runtime_dir_missing"

	// VMMaxMapCountLow: vm.max_map_count is below 262144, which Elasticsearch
	// needs and Qdrant's mmap sizing depends on. Error.
	VMMaxMapCountLow = "vm_max_map_count_low"

	// DiskLow: free space on the /rag filesystem is under the configured
	// reserve (default 200 GiB). Warn, and an error for backup/restore.
	DiskLow = "disk_low"

	// ESHeapSumHigh: the sum of the exclusive Elasticsearch heaps plus 1g for
	// each shared store exceeds half of MemTotal. Warn.
	ESHeapSumHigh = "es_heap_sum_high"

	// SudoersGroup: informational listing of ADR-0007's fleet-admin group
	// members, so a review sees who can act as the service account. Info.
	SudoersGroup = "sudoers_group"

	// DormantProvisionedDirs: the tenant runs on shared stores but has
	// per-tenant store directories provisioned. Warn — and error when a
	// bin/up.sh exists that would start empty instances on the block's store
	// ports while the config points elsewhere. The ctl never edits that file.
	// No op raises the warning: the start/restart plan never starts a shared
	// store, so only the bin/up.sh error blocks them (see preconditions).
	DormantProvisionedDirs = "dormant_provisioned_dirs"

	// StoreURLDisallowed: a store URL is not loopback http on a port in the
	// tenant's block or in the external-store set. Error: the daemon refuses
	// to probe it.
	StoreURLDisallowed = "store_url_disallowed"

	// CapabilitiesUnconfirmed: every store capability is still false, so no
	// op may stop, purge, snapshot or restore this tenant's stores. Info —
	// the expected state for every adopted tenant.
	CapabilitiesUnconfirmed = "capabilities_unconfirmed"

	// StoresUnconfirmed: a store leg this tenant owns EXCLUSIVELY still has
	// `capabilities.stop` false, so the ctl may not start or stop it. Warn on
	// its own — an adopted tenant is supposed to be in this state, and its
	// stores go on running perfectly well — and an ERROR for `handover`, which
	// is the op that would otherwise move the API to the service account and
	// leave the tenant's own qdrant/elasticsearch/postgres running as whoever
	// started them. That is not a handover; it is a tenant split across two
	// accounts, with no single account able to restart it.
	//
	// It is NARROWER than capabilities_unconfirmed, which says "nothing is
	// confirmed anywhere" and is info: this one names the legs that matter and
	// is scoped to exclusive ownership, because confirming `stop` on a SHARED
	// store would be confirming the ctl may take other tenants down with it.
	//
	// Cleared by `adopt <t> --readopt --confirm-stores <legs>`, which re-reads
	// the process identity, the binds and the exclusivity from /proc before it
	// flips anything — and which TOLERATES this finding (preconditions.go),
	// since an op refused by the finding it repairs is an op nobody can run.
	StoresUnconfirmed = "stores_unconfirmed"

	// OwnerNotInEnum: the account running a tenant's API is not one of the
	// contract's owners (svcbvbrc|wilke), so the row adopt would write is one
	// registry.Load can never read back. Error: the commit is refused rather
	// than recording either the unloadable value silently or a legal-looking
	// substitute that is not true.
	OwnerNotInEnum = "owner_not_in_enum"

	// CtlSupervisedRow: the tenant this `adopt --readopt` is re-previewing is
	// one the CONTROL PLANE runs (`supervisor` is not `manual`), so the run
	// does not re-derive its ownership or its supervision. Warn, raised by
	// adopt at preview time so an operator sees it BEFORE the commit.
	//
	// It exists because of what happened on 2026-09-17. Minutes after the
	// first successful handover left hackathon at owner `svcbvbrc`,
	// supervisor `instance`, state `active` and `handover.phase: taken`, a
	// `--readopt` run as wilke — to refresh the key ledger after an edit to
	// secrets.env — rewrote the row as owner `wilke`, supervisor `manual`,
	// and dropped the handover block. Nothing was wrong with the host: the
	// re-adoption re-derived from probes that CANNOT see another account's
	// processes (the listen table joins sockets to pids through
	// /proc/<pid>/fd, which exposes this account's own sockets and no
	// others), and then defaulted the fields it could not observe.
	//
	// The row that came out described wilke/manual over processes that were
	// svcbvbrc's: `tenant restart` refused it as hand-started, `fleet start
	// --all` skipped it, and `ops/coconut/restore.sh` would have started a
	// SECOND copy of the tenant at the next reboot. Ownership and supervision
	// are decisions a handover makes, not facts a probe reads, so a
	// ctl-supervised row keeps them and a contradicting probe becomes a drift
	// row instead.
	CtlSupervisedRow = "ctl_supervised_row"

	// CtlRunsTenant: a plain `adopt` (no --readopt) was pointed at a tenant
	// whose API is run by the control plane's own account. Adoption is for a
	// HAND-STARTED tenant; a fresh row over a ctl-run one would record
	// `supervisor: manual` for processes the ctl supervises. Error — and the
	// refusal is the PREVIEW's rather than the commit's, because `--force` is
	// for recording a row that is merely awkward, not for unlearning that the
	// control plane runs this tenant.
	CtlRunsTenant = "ctl_runs_tenant"

	// ESSnapshotsDirMissing: an exclusively-owned Elasticsearch store has no
	// <data_dir>/elasticsearch/snapshots directory, which its unit binds as
	// path.repo. apptainer refuses a bind whose SOURCE does not exist, so the
	// unit fails to start — the directory is not optional, it is a
	// precondition of starting ES at all. Warn on its own (a stopped tenant
	// is not broken by it) and an error for the ops that start the store:
	// see preconditions.go.
	ESSnapshotsDirMissing = "es_snapshots_dir_missing"

	// APIBindDrift: the registry's api.bind differs from the bind the live API
	// process is actually using. That is the NORMAL state between `tenant
	// set-bind` and the tenant's next restart — the bind reaches uvicorn as a
	// command-line argument at start-up — so it is a drift row rather than a
	// finding doctor raises: the decision is recorded, the process has not
	// caught up, and a re-adoption keeps the decision and writes this down.
	// Warn, recorded by adopt on the row.
	APIBindDrift = "api_bind_drift"

	// ESHeapDrift: the live ES heap differs from what provision.env records.
	// Warn; recorded as a registry drift row by adopt.
	ESHeapDrift = "es_heap_drift"

	// ESHeapUnparsable: a recorded Elasticsearch heap is not <n><k|m|g>, so
	// it cannot enter the es_heap_sum_high sum and that sum is an
	// under-estimate. Warn — loudly, because the alternative (counting it as
	// zero) hid the largest heap on the host.
	ESHeapUnparsable = "es_heap_unparsable"

	// StoreNotListening: a store the tenant owns exclusively has no listener.
	// Warn: the tenant's API is up but half its data path is down.
	StoreNotListening = "store_not_listening"

	// StoreListensNonLoopback: a store the tenant owns exclusively (qdrant
	// HTTP/gRPC, elasticsearch HTTP/transport, a local postgres) has a
	// listener on an address that is not loopback while the row's
	// stores.bind is loopback (absent or `loopback`; a local postgres is
	// always loopback). Read from the kernel's socket table — the store is
	// never contacted. The normal state of a store started before the ctl
	// rendered a bind, until its next start (GHSA-w4w3-v9g6-hx87): the
	// rendered command has changed and the running process has not. Warn,
	// and no op is refused over it — `tenant restart <t> --only qdrant,es` is
	// the repair, and nothing restarts a store on its own.
	StoreListensNonLoopback = "store_listens_non_loopback"

	// PostgresPortDrift: provision.env's TENANT_PG_PORT is not the +5 port of
	// the tenant's block. Ports in the registry are evidence of what was
	// allocated, and the block is what every other reader computes, so the
	// block wins and the disagreement is reported rather than silently
	// preferred one way or the other. Warn.
	PostgresPortDrift = "postgres_port_drift"

	// PostgresNotListening: the tenant's relational store is a DEDICATED
	// instance (stores.postgres.kind == "local", i.e. `new-tenant.sh
	// --postgres local`) and the tenant is active, but nothing listens on
	// stores.postgres.port. Its ACL, job and collection state all live in
	// that server, so this is not a degraded leg — the API cannot answer.
	// Warn rather than error for the same reason PortNotListening is a warn:
	// an unconditional error would refuse `start`, the very op that fixes it
	// (preconditions.go decides where it must be fatal).
	//
	// A `sqlite` tenant has no server to miss, and an `external` one points
	// at a host the ctl does not manage — neither raises it.
	PostgresNotListening = "postgres_not_listening"

	// UIPortNotListening: the registry records a dev-mode UI port with no
	// listener, so the gateway's UI route 502s. Warn.
	UIPortNotListening = "ui_port_not_listening"

	// UIDistMissing: the tenant's UI is recorded as `static`, but
	// <data_dir>/ui/dist/index.html is not a regular file. The gateway
	// aliases that directory and `try_files` falls back to that exact file,
	// so every path under the UI route answers 404. Error: the row would
	// describe a gateway mount with nothing behind it, and the build that
	// fills it is a step the ctl does not take for the tenant.
	UIDistMissing = "ui_dist_missing"

	// UnsupportedEnvKey: a key in tenant.env that the settings classification
	// table does not know. Recorded as drift, never rendered. Info.
	UnsupportedEnvKey = "unsupported_env_key"

	// RetiredEnvKey: a key in tenant.env that a decision retired and the API
	// now REFUSES TO BOOT with (GOWE_TOOL_IMAGE, ADR-0010 decision 5, #655).
	// The detail names the decision and says to remove the key. Warn: the
	// tenant will not start on its next restart until it is gone.
	RetiredEnvKey = "retired_env_key"

	// APIKeyRoleUnknown: an API_KEY_ROLES entry names a role outside
	// {admin, user}. The key is recorded as `user` and the original is kept
	// in the finding. Warn.
	APIKeyRoleUnknown = "api_key_role_unknown"

	// ExternalRefOutsideDataDir: a configuration key points at a file outside
	// the tenant's data dir; it is backed up by reference and never moved.
	// Info.
	ExternalRefOutsideDataDir = "external_ref_outside_data_dir"

	// UnmanagedFiles: files under the tenant tree that no renderer produces
	// (*.bak-*, backup-*/, 0-byte *.db, *.orig, *.recovered). Info — listed
	// so nothing is silently orphaned.
	UnmanagedFiles = "unmanaged_files"

	// DataDirOffLayout: the adopted data dir is not <rag_root>/data/tenants/
	// <manifest_name>. Info: legal, but every path convention downstream is
	// then explicit rather than derived.
	DataDirOffLayout = "data_dir_off_layout"

	// APIBindFromScript: the API was not listening, so `api.bind` was read
	// from the `--host` in the tenant's own launch script rather than from a
	// live command line. Info: still evidence, one step removed.
	APIBindFromScript = "api_bind_from_script"

	// APIBindAssumed: nothing could be observed about the API's bind — no
	// listener on the API port (a stopped tenant, or a host where the
	// listener→pid mapping is unreadable) and no `--host` in a launch script
	// — so the contract's default 127.0.0.1 was recorded. Warn: the row is a
	// default, not an observation, and the tenant's next start confirms or
	// corrects it. The alternative was an empty bind, which registry.Save
	// refuses against contracts/ctl/schemas/registry.json, so adopt could not
	// commit a stopped tenant at all.
	APIBindAssumed = "api_bind_assumed"

	// HomePathInProduction: a registry path (data_dir, worktree, python_env,
	// an artifact's worktree), a ctl.env host-tool value, or a tenant's live
	// API process cwd/argv[0] resolves under /home or starts with ~ — the
	// plan's "nothing in production may reference a home directory" bar
	// (Production layout: install-ops, node under /rag/tools,
	// rebase-worktree). Warn, never error: this sweep exists to make the
	// production-layout migration's progress (and any regression back into
	// $HOME) visible, not to block an op the way worktree_outside_mirror or
	// secrets_unreadable_by_ctl do for the specific things a home-directory
	// checkout breaks.
	HomePathInProduction = "home_path_in_production"

	// JobEngineUnavailable: the job store this deployment's daemon opens is
	// one it cannot write — its `jobs.db`, or one of the SQLite sidecars
	// (`jobs.db-wal`, `jobs.db-shm`) beside it, belongs to another account.
	//
	// That is not a theory about the file: it is what SQLite needs. A WAL
	// database is opened read-WRITE only if the engine can write all three
	// files, so one sidecar with the wrong owner is a daemon whose entire
	// mutation surface answers 409 `refused` — reads, `doctor` and the
	// dashboard all working perfectly — until somebody notices.
	//
	// It happened on 2026-09-17: a `--direct` run by wilke against the
	// daemon's own CTL_STATE_DIR created wilke-owned sidecars beside
	// svcbvbrc's store. Error, and the detail names the files and the repair.
	// `--direct` now refuses another account's state dir outright, so this
	// finding is the second net rather than the first.
	JobEngineUnavailable = "job_engine_unavailable"

	// BackupRecipientsMissing: <CtlConfigDir>/backup-recipients.txt is
	// absent, names no recipient, or does not parse. Every backup is then
	// written WITHOUT the tenant's secret files (never with them in the
	// clear), and `backup --secrets require` is refused at plan time. Warn,
	// fleet-level, and deliberately in no op's precondition set: a backup
	// without secrets is still a backup, and the refusal that matters is the
	// plan's own. The repair is `ragstack-ctl fleet backup-identity init`.
	BackupRecipientsMissing = "backup_recipients_missing"

	// PreHandoverCopyPresent: a `data.pre-handover-<ts>` directory is sitting
	// beside a tenant's postgres data directory — the ORIGINAL, from the
	// handover take that had to copy it because postgres refuses a data
	// directory it does not own.
	//
	// Info, not a warning: leaving it is correct. It is the only copy of the
	// tenant's postgres as the releasing account had it, `--abandon` renames
	// it back, and a commit deliberately does not delete it. What it must not
	// do is be forgotten — it is a second copy of a database on a shared
	// filesystem — so doctor names it until somebody removes it.
	PreHandoverCopyPresent = "pre_handover_copy_present"

	// TenantQuarantined: the row's state is `quarantined` (or
	// `decommissioned`) — its units are gone, its data tree was renamed to
	// quarantine.dir and its worktree removed. Info. It says that the
	// live-tree checks (ui dist, env files, snapshots dir, worktree, stores,
	// permissions, capabilities, port_not_listening) were NOT run for this
	// row: every one of them would fail by construction, and before this
	// finding existed they did — ui_dist_missing alone made the fleet red
	// for as long as a quarantined row existed, and `purge` (whose gate is
	// the op-scoped doctor) could never pass on a real host. Only the
	// quarantine checks below run instead.
	TenantQuarantined = "tenant_quarantined"

	// QuarantinedButListening: something listens on a port of a quarantined
	// (or decommissioned) row's block. Such a row runs nothing, so this is
	// somebody else's process on ports the registry still reserves for it —
	// and purge's own run-time probe refuses for exactly this reason. Error.
	QuarantinedButListening = "quarantined_but_listening"

	// QuarantineTreeMissing: the row's quarantine.dir is not there, holds no
	// RECOVERY.json, or the row records no quarantine.dir at all. Warn, not
	// error: purge treats an absent tree as already removed (an interrupted
	// earlier purge), and a tree without its note is refused by purge's own
	// run-time probe; doctor names the condition so it is seen first.
	QuarantineTreeMissing = "quarantine_tree_missing"

	// ArchiveMissing: the bundle a quarantined row names — quarantine.bundle
	// or last_backup.bundle — is not on disk. Warn: the tenant can no longer
	// be rebuilt from what its row says it can be rebuilt from.
	ArchiveMissing = "archive_missing"

	// QuarantinedButRouted: the live gateway still routes a quarantined (or
	// decommissioned) row. The renderer drops such rows, so this means the
	// gateway was not re-applied after the decommission: the route answers
	// 502. Warn; `ragstack-ctl gateway apply` is the repair.
	QuarantinedButRouted = "quarantined_but_routed"

	// ServerImageMissing: the row is in image mode (`server_image` present)
	// and the image file it names is not there (or is not a regular file).
	// Warn on its own; `start` and `update-code` — the ops that would run the
	// file — raise it to error. Every other op (stop, backup, decommission,
	// purge, handover) stays available on such a tenant.
	ServerImageMissing = "server_image_missing"

	// ServerImageMismatch: the image file a row runs from hashes to something
	// other than the sha256 its server_image records — rebuilt, truncated or
	// swapped in place. Warn on its own, raised to error for `start` and
	// `update-code` (the same reasoning as server_image_missing).
	//
	// Hashing a SIF is a quarter of a gigabyte of reading, so it is cached per
	// (path, size, mtime) for the life of the process and RECOMPUTED only under
	// `--op update-code` or `--op start` — the two ops that are about to run
	// the file. Any other run reports a mismatch only from a cached hash; with
	// no cached hash it says nothing.
	ServerImageMismatch = "server_image_mismatch"

	// ServerImageUnregistered: the row's server_image names an image that is
	// not in the fleet's `server_images` (prepared and since removed, or a
	// hand-edited row). Warn: the row still records what it runs, but no
	// prepare vouches for it.
	ServerImageUnregistered = "server_image_unregistered"

	// ImageDirOutsideBindRoots: an image-mode row's GOWE_IMAGE_DIRS names a
	// directory outside the daemon's approved API bind roots
	// (CTL_API_BIND_ROOTS). The API instance sees only the paths bound into
	// it, so its tool-image boot check would look for the image in a directory
	// it cannot see. Warn; the repair is widening CTL_API_BIND_ROOTS or moving
	// the directory.
	ImageDirOutsideBindRoots = "image_dir_outside_bind_roots"

	// EndpointHostNotAllowed: a URL-valued executable-surface setting in the
	// tenant's tenant.env (LLM_ENDPOINT, GOWE_URL, a QDRANT_COLLECTION_ROUTES
	// value, an EMBEDDING_ENDPOINTS element, …) names a host outside
	// CTL_ALLOWED_ENDPOINT_HOSTS (#714). Warn: the tenant runs, but
	// `env set-surface` would refuse that value today — either the host is
	// one the operator meant to allow (add it to ctl.env) or the setting
	// predates the allowlist and points somewhere nobody decided on. Empty
	// values are skipped.
	EndpointHostNotAllowed = "endpoint_host_not_allowed"

	// QdrantDataDirMissing: the row moves its qdrant data dir
	// (stores.qdrant.data_dir) and `<that dir>/storage` is not a directory.
	// The qdrant unit is conditioned on it (ConditionPathIsDirectory) and
	// apptainer refuses a bind whose source is missing, so the store will not
	// start. Warn on its own, an error for the ops that start the store (see
	// preconditions.go) — the class of es_snapshots_dir_missing.
	QdrantDataDirMissing = "qdrant_data_dir_missing"

	// QdrantDataDirSymlink: the row's qdrant data dir, its storage/, or any
	// component between the root that admits it (a store root, or the row's
	// data_dir) and the dir is a symlink. A bind is a mount of whatever the link resolves to, so a link
	// is a store whose real location nothing in the registry records (and
	// restore.sh refuses to start it). Error.
	QdrantDataDirSymlink = "qdrant_data_dir_symlink"

	// StoreDataRootsInvalid: CTL_STORE_DATA_ROOTS does not parse, or one of
	// its roots equals, contains or lies under an approved root or a
	// CTL_API_BIND_ROOTS entry (internal/ctl/storeroots, the same check the
	// daemon and --direct refuse their start with). Error.
	StoreDataRootsInvalid = "store_data_roots_invalid"

	// StoreDataRootsUnreadable: CTL_STORE_DATA_ROOTS is not in this
	// process's environment and <ctl config dir>/ctl.env exists but this
	// account cannot read it, so the store roots are UNKNOWN (not "none").
	// Warn: every moved row is then judged against no store root, and this
	// finding says why. An absent ctl.env raises nothing.
	StoreDataRootsUnreadable = "store_data_roots_unreadable"

	// StoreDataRootWritable: a store data root, or an existing directory
	// between it and a row's moved qdrant dir (/qdrant/tenants), is writable
	// by its group or by other, so any member could plant a symlink below it. Warn — the drivers
	// and the pre-start check refuse to follow such a link — raised whether or
	// not a row uses the root yet. Repair: create the tenant dirs as the ctl
	// account, chmod the root 2750/0755 and grant per tenant dir.
	StoreDataRootWritable = "store_data_root_writable"

	// QdrantDataDirOutsideRoots: the row's qdrant data dir is neither
	// strictly under one of the configured store data roots
	// (CTL_STORE_DATA_ROOTS in ctl.env) nor strictly under the row's own
	// data_dir (registry.Tenant.QdrantDataDirAllowed). start, restart and
	// backup refuse such a row at plan time, and the files and instance
	// drivers would refuse its paths anyway. WARN on its own, an ERROR for
	// start, restart and backup (preconditions.go), so stop and the repair
	// ops stay possible on the tenant. Repair: add the dir's volume to
	// CTL_STORE_DATA_ROOTS (restart the daemon; a --direct run re-reads
	// ctl.env every call), or move the store back and remove the field.
	QdrantDataDirOutsideRoots = "qdrant_data_dir_outside_roots"

	// QdrantDataDirRootNotMounted: the row's qdrant data dir is outside the
	// /rag tree and the deepest mount containing it (this process's
	// /proc/self/mountinfo) is the root filesystem itself. A dir moved off
	// /rag is moved onto a store filesystem; landing on `/` means that
	// filesystem is not mounted (or was never set up), and a qdrant started
	// there writes its collections onto the root fs. Error. The instance
	// supervisor makes the same check before it starts the store (PR2).
	QdrantDataDirRootNotMounted = "qdrant_data_dir_root_not_mounted"

	// QdrantDataDirDropped: a re-adoption found the row's qdrant leg no longer
	// exclusive, so the stores.qdrant.data_dir the old row carried (allowed
	// only on an exclusive store) is not carried onto the new one. Warn: the
	// moved directory still holds whatever the tenant's qdrant wrote there,
	// and nothing in the registry names it any more.
	QdrantDataDirDropped = "qdrant_data_dir_dropped"
)

// The two names a handover's postgres migration leaves in
// `<data_dir>/postgres`, and the reason both are constants HERE: doctor scans
// the disk for them long after the commit has cleared the registry row that
// named them, and ops/pgdata.go — which creates them — takes its spelling from
// these, so the two halves cannot drift.
const (
	// PreHandoverDirPrefix names the ORIGINAL cluster after the take renamed
	// it aside: `data.pre-handover-<ts>`.
	PreHandoverDirPrefix = "data.pre-handover-"
	// HandoverDumpPrefix names the release's `pg_dump -Fc` archive:
	// `handover-<ts>.dump`. It is what the take restores, and the only form in
	// which one account can hand another a postgres on this host.
	HandoverDumpPrefix = "handover-"
)
