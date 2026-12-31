# ops/coconut — reboot-safe operation of the coconut service stack

| script | does | touches the system? |
|---|---|---|
| `snapshot.sh [dir]` | captures every listener, apptainer instance (with real binds), GPU placement, store listings, health, mango, code/config identity into `dir/snapshot.json` and renders `dir/INVENTORY.md` (via `render_inventory.py`, prepending `NOTES.md`) | no — read-only |
| `pre-reboot.sh [--dry-run] [--all]` | graceful stop in reverse dependency order, by pid file / port / instance name with cwd+cmdline verification; never by name pattern | yes — stops services |
| `restore.sh [--dry-run] [--only G] [--skip G] [--proxy]` | starts everything in dependency order with health waits; idempotent (skips what already runs) | yes — starts services |
| `verify.sh [baseline-dir]` | fresh snapshot, diffed against the baseline; exit 1 on any regression | no — read-only |
| `compose_tool.py validate\|list\|get\|order\|check` | reads `compose.yaml` (below): checks its shape, prints facts for the shell scripts, a start/stop order, and `check` compares the file with the live host (health probes, GPU placement, undeclared listeners); exit 1 on a difference | no — read-only |
| `qdrant-census.sh [--stable] <port-or-url>...` | per collection: status, exact `points_count`, `segments_count`, vector config, aliases (`--stable`: without the volatile status/segments) — sorted JSON to diff before/after a qdrant data-dir move ([runbook](../../docs/runbooks/qdrant-data-dir.md)); exit 1 on any HTTP error | no — read-only |

## Which tenants these scripts know

`ragstack-ctl tenant list` — the control plane's registry — is the source of truth for which
tenants exist and on which ports. Until PR-E teaches these scripts to read that registry, each one
carries a **literal** list, and a tenant missing from it simply does not come back after a reboot.
Today that list is five: `lucid-next` :24000, `asm-next` :24020, `dev` :24040, `demo` :24060 and
`hackathon` :24080 (added 2026-09-15). `hackathon` also has three dedicated stores
(`qdrant-hackathon` :24081, `elasticsearch-hackathon` :24083, `postgres-hackathon` :24085, started
through the generated `/rag/data/tenants/hackathon/bin/up.sh`) and a **static** UI that nginx serves
from `ui/dist` — so it belongs in the stores and apis lists but never in the Vite UI loops.

> **`hackathon` was decommissioned on 2026-12-23** and its data purged (see `STATUS.md`). The
> lines above, the `ragstack-hackathon` worker group in `compose.yaml` and the `restore.sh`
> worker counts below describe the layout as of their dates.

Adding a tenant means editing `restore.sh` (stores + both api loops), `pre-reboot.sh` (the API stop
loop + the store list in step 7) and `snapshot.sh` (the store ports + the health loop).
`python/tests/unit/test_coconut_reboot_tenants.py` asserts those lists stay in step, so the next
addition cannot be half-done silently.

Read `NOTES.md` first: it lists what needs an admin (sysctl persistence, the gateway unit), what
was found to be already broken, and the order of operations for a planned reboot. The 2026-09-10
baseline and copies of these scripts are in `/rag/backups/reboot-2026-09-10/`.

Host bootstrap for `ragstack-ctl` (ragops group, linger, `user@<uid>` drop-in, sysctl, the gateway unit above, ctl dirs) is automated in [`ops/ansible/`](../ansible/README.md); NOTES.md admin items 1–3 map to its `root` tag.

## `compose.yaml` and `compose_tool.py`

`compose.yaml` is a Compose-format **description** of every service on coconut that the control
plane does not manage: shared stores, sidecars, the SFR endpoints, GoWe and its PostgreSQL, Shock +
MongoDB (test deployment), monitoring, the gateway, hand-started UIs, and — for reference and
probing only — the mango services the stack calls (`x-external-services`). Nothing executes it
(no Docker here). Its header documents the `x-` keys; the ones tools read are `x-desired`
(`running` default, `stopped`, `external`), `x-health` (`{url, expect}` / `{port}` / `{process}`),
`x-gpu`, `x-workers: {count, group}`, `stop_grace_period`, `depends_on`, `x-stop-after` and
`x-check`.

```bash
python3 ops/coconut/compose_tool.py validate            # shape, duplicate ports, unknown deps, cycles
python3 ops/coconut/compose_tool.py list --section host --desired running --match 'sfr-*' --field port --field x-gpu
python3 ops/coconut/compose_tool.py get gowe-worker-model-router stop_grace_period
python3 ops/coconut/compose_tool.py order stop
python3 ops/coconut/compose_tool.py check [--json]      # read-only: file vs live host
```

`compose_tool.py` is stdlib plus PyYAML. `/usr/bin/python3` has PyYAML on coconut; where it does
not, the tool re-executes itself with `/rag/envs/ragstack/bin/python`, and exits 3 when neither
can import it. Exit codes: 0 ok, 1 problems/difference, 2 usage or parse error, 3 no PyYAML.

**What the file drives today** (each read falls back to the script's built-in value with a
one-line `! … compose.yaml not usable … using the built-in value` warning; a missing, unparsable
or invalid file never stops a run):

| script | from compose.yaml | built-in fallback |
|---|---|---|
| `restore.sh` sfr | the `sfr-*` ports + GPUs that are `x-desired: running` | all six, :900N on GPU N-1 |
| `restore.sh` gowe | expected worker total and per-group counts (`x-workers`) | 18 = default 11, ragstack-hackathon 4, ragstack-dev 2, model-router 1 |
| `restore.sh` shock | whether to run `/qdrant/shock/bin/shockctl start` (`shock` desired) | running |
| `pre-reboot.sh` 4 | how long to wait for each worker group after SIGTERM (`stop_grace_period`; never SIGKILL) | 630 s |
| `pre-reboot.sh` 6 | the `sfr-*` ports to stop — all of them, whatever `x-desired`, plus :9001–:9006 | :9001–:9006 |

**Not driven by the file yet:** the shared stores' launch arguments, the sidecars, GoWe's own
launch (still `start-gowe.sh`), monitoring, the gateway, the stop order inside `pre-reboot.sh`
(hand-written; `order stop` agrees with it) and anything about tenants (the registry). Those
scripts stay authoritative and the file must be kept in step with them by hand.

The scripts find the tool next to themselves, then at `/rag/bin/compose_tool.py`; the tool reads
the `compose.yaml` next to itself unless `COMPOSE_FILE` names another. Deploying means copying
`compose.yaml` and `compose_tool.py` into `/rag/bin` with the scripts — without them the deployed
scripts run on their built-in values and say so.
