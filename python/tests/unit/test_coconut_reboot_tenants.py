"""The coconut reboot runbook is REGISTRY-DRIVEN (``ops/coconut/``).

``restore.sh``, ``pre-reboot.sh`` and ``snapshot.sh`` used to carry literal
lists of tenants — which APIs to start and stop, which apptainer instances were
stores, which ports to probe — and a tenant missing from any one of them
silently did not come back after a reboot. That is how ``hackathon`` came to be
absent from all of them while attendees were using it.

Since PR-E the lists are gone: the three scripts read
``/rag/data/tenants/registry.json`` (the two bash ones with ``jq``, the Python
one with ``json.load``) and derive every tenant fact from the row. So the thing
worth asserting has changed shape. It is no longer "is every tenant in every
list" — it is:

* no tenant NAME and no tenant PORT is spelled in the executable text at all,
  so there is no list left to forget one from;
* the registry really is read, and its structure used (owner, ui.mode,
  api.bind, stores.*.instance) rather than merely opened;
* a row handed over to the control plane (``owner: svcbvbrc``) is skipped, so
  two starters never race for one port;
* ``--tenant NAME`` exists on both bash scripts and is name-validated, because
  it is the rollback half of a handover;
* a ``static`` UI never enters a Vite loop — it has no process, and waiting for
  one is a timeout for a tenant that is perfectly healthy.

These assertions are deliberately string/regex based: the subject is the text
of two bash scripts and one embedded Python program. The last two tests are the
exception — they RUN ``restore.sh --dry-run`` against a synthetic registry in a
temporary directory and read the plan it prints, which is the only way to prove
the derivation end to end.
"""
from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
from pathlib import Path

import pytest

OPS = Path(__file__).resolve().parents[3] / "ops" / "coconut"

# The tenants that exist on coconut today. NONE of them may appear in the
# executable text of any of the three scripts: that is the whole point.
LIVE_TENANT_NAMES = ("lucid-next", "asm-next", "hackathon", "demo")
# The ports those tenants hold. `dev` is not in the name list above — it is an
# ordinary English word that appears in `ui.mode == dev`, in paths and in
# comments — so it is covered by its ports instead.
LIVE_TENANT_PORTS = (
    "24000", "24020", "24040", "24060", "24080",           # APIs
    "24041", "24043", "24081", "24083", "24085", "24003",  # per-tenant stores
    "5210", "5211", "5212", "8090",                        # Vite dev servers
)


@pytest.fixture(scope="module")
def restore() -> str:
    return (OPS / "restore.sh").read_text()


@pytest.fixture(scope="module")
def pre_reboot() -> str:
    return (OPS / "pre-reboot.sh").read_text()


@pytest.fixture(scope="module")
def snapshot() -> str:
    return (OPS / "snapshot.sh").read_text()


def _code(text: str) -> str:
    """The script minus its full-line comments — what actually executes."""
    return "\n".join(line for line in text.splitlines() if not line.lstrip().startswith("#"))


# --------------------------------------------------------------------------- #
# No lists left to forget a tenant from
# --------------------------------------------------------------------------- #

@pytest.mark.parametrize("script", ["restore.sh", "pre-reboot.sh", "snapshot.sh"])
@pytest.mark.parametrize("name", LIVE_TENANT_NAMES)
def test_no_tenant_name_is_spelled_in_the_code(script, name):
    """A tenant name in the executable text is a list somebody has to maintain.

    GoWe's worker GROUPS are the documented exception. `ragstack-hackathon` is
    the name of a worker pool in GoWe's own configuration, not a registry row —
    a labelled submission never falls back to another group, so the count is
    asserted per group (#563) and the name has to be spelled. It is excluded by
    its `ragstack-` prefix rather than by name, so a second such group is
    covered too.
    """
    code = _code((OPS / script).read_text())
    hits = [line.strip() for line in code.splitlines()
            if name in line and f"ragstack-{name}" not in line]
    assert hits == [], (
        f"{script} names the tenant {name!r} in code — the registry is the list:\n  "
        + "\n  ".join(hits)
    )


@pytest.mark.parametrize("script", ["restore.sh", "pre-reboot.sh", "snapshot.sh"])
@pytest.mark.parametrize("port", LIVE_TENANT_PORTS)
def test_no_tenant_port_is_spelled_in_the_code(script, port):
    """Ports are the other half of the same list. The shared stores' ports are
    allowed (they belong to no tenant) and are asserted separately below."""
    code = _code((OPS / script).read_text())
    hits = [line.strip() for line in code.splitlines() if re.search(rf"\b{port}\b", line)]
    assert hits == [], (
        f"{script} carries the tenant port {port} in code — it comes from the row:\n  "
        + "\n  ".join(hits)
    )


def test_the_shared_stores_are_still_literal(restore, pre_reboot):
    """The furniture is NOT registry-driven and must not become so by accident:
    the shared qdrant/elasticsearch/postgres/redis/neo4j belong to no tenant, and
    a `--tenant` restore must leave them exactly where it found them."""
    code = _code(restore)
    for port in ("6333", "6343", "9200"):
        assert port in code, f"restore.sh no longer starts or waits for the shared store on :{port}"
    assert "the shared stores are not this tenant's and are left alone" in code
    assert "neo4j-dev" in _code(pre_reboot), \
        "neo4j-dev is in no registry row and must stay literal until something records it"


# --------------------------------------------------------------------------- #
# The registry is really read, and its structure used
# --------------------------------------------------------------------------- #

@pytest.mark.parametrize("script", ["restore.sh", "pre-reboot.sh"])
def test_the_bash_scripts_read_the_registry_with_jq(script):
    code = _code((OPS / script).read_text())
    assert "REGISTRY=${REGISTRY:-" in code, f"{script}: the registry path is not overridable"
    assert "JQ=${JQ:-/usr/bin/jq}" in code, f"{script}: jq is not resolved to an absolute path"
    assert "reg_ready" in code and "reg_rows" in code, f"{script}: no registry helpers"
    # display_order is the order the gateway advertises; a script that ignored
    # it would start the tenants in whatever order jq's `keys` returned.
    assert "display_order" in code, f"{script}: the tenant order is not the registry's"


def test_snapshot_reads_the_registry_in_python(snapshot):
    code = _code(snapshot)
    assert "json.load(fh)" in code and "REGISTRY" in code
    assert "def reg_tenants()" in code and "def reg_store_ports(" in code
    # A snapshot must not fail for want of a registry: it is the thing verify.sh
    # diffs against, and half a baseline is better than none.
    assert "the per-tenant sections will be empty" in code


@pytest.mark.parametrize("script", ["restore.sh", "pre-reboot.sh"])
def test_a_handed_over_tenant_is_skipped(script):
    """`owner: svcbvbrc` means the control plane starts it from its own @reboot
    line. Two starters for one tenant is two servers on one port."""
    text = (OPS / script).read_text()
    code = _code(text)
    assert "svcbvbrc" in code, f"{script} does not look at the row's owner"
    assert "== svcbvbrc" in code, f"{script} does not skip a row owned by the service account"
    assert "fleet start --all" in text or "tenant stop" in text, \
        f"{script} does not say WHAT starts or stops a handed-over tenant instead"


@pytest.mark.parametrize("script", ["restore.sh", "pre-reboot.sh"])
def test_tenant_scoped_runs_exist_and_validate_the_name(script):
    """`--tenant NAME` is the rollback half of a handover (PR-E: release → take
    → restore.sh --tenant <n>)."""
    code = _code((OPS / script).read_text())
    assert "--tenant)" in code, f"{script} has no --tenant flag"
    assert "^[a-z][a-z0-9-]{0,31}$" in code, \
        f"{script} does not validate --tenant against the tenant-name grammar"


def test_the_api_launch_is_derived_from_the_row(restore):
    """Bind, port, pidfile, log, worktree and python env all come from the row —
    api.bind especially: it is where `tenant set-bind` writes, and a script that
    kept `--host 0.0.0.0` would undo that at the next reboot."""
    code = _code(restore)
    for field in ("'.api.bind'", "'.ports.api'", "'.api.pidfile'", "'.api.log'",
                  "'.worktree'", "'.python_env'", "'.data_dir'"):
        assert field in code, f"restore.sh does not read {field} from the registry row"
    assert '--host "$bind"' in code, "restore.sh does not launch uvicorn with the row's bind"
    api_section = code.split("== tenant APIs")[-1].split("== tenant UIs")[0]
    assert "0.0.0.0" not in api_section, "the API launch still carries a hard-coded bind"
    # ADR-0007: /v1/version must report the artifact this launch actually runs.
    assert "RAGSTACK_GIT_TAG" in code and "RAGSTACK_GIT_SHA" in code
    assert "describe --tags --always" in code and "rev-parse HEAD" in code
    assert "safe.directory" in code, \
        "git must be called with -c safe.directory=* — tenant worktrees can be owned elsewhere"


def test_the_store_instances_come_from_the_row(restore, pre_reboot):
    for script, text in (("restore.sh", restore), ("pre-reboot.sh", pre_reboot)):
        code = _code(text)
        for field in ("'.stores.qdrant.instance'", "'.stores.elasticsearch.instance'",
                      "'.stores.postgres.kind'"):
            assert field in code, f"{script} does not read {field}"
        assert "exclusive" in code, \
            f"{script} does not distinguish an exclusive leg from a shared one"
    code = _code(restore)
    # The heap, the image and the ports come from the ROW, not from the
    # tenant's own up.sh — see test_qdrant_and_es_are_rebuilt_from_the_row.
    for field in ("'.stores.elasticsearch.heap'", "'.stores.elasticsearch.sif'",
                  "'.stores.qdrant.sif'", "'.ports.es_transport'",
                  # read inside the jq expression that builds the env object
                  "$t.ports.qdrant_grpc"):
        assert field in code, f"restore.sh does not read {field} from the registry row"
    assert "extra_env" in code, \
        "restore.sh ignores stores.*.extra_env, which is the environment the store is really running with"


def test_qdrant_and_es_are_rebuilt_from_the_row_not_from_up_sh(restore):
    """``up.sh`` is a PROVISION-TIME artefact and its values drift.

    dev's says ``ES_JAVA_OPTS=-Xms512m -Xmx512m``; the elasticsearch that has
    been serving dev for months runs with 1g, the registry records that
    (``stores.elasticsearch.heap``, ``extra_env``) and carries an
    ``es_heap_drift`` row saying the two disagree. A restore that ran up.sh
    would quietly halve the heap of a store that came back after a reboot.

    So up.sh is used for exactly one thing — the postgres leg, whose generated
    password must not appear in this repo — and qdrant and elasticsearch are
    rebuilt from the row.
    """
    code = _code(restore)
    assert "tenant_qdrant_up" in code and "tenant_es_up" in code, \
        "restore.sh has no per-kind reconstruction"
    # The launcher is reached from the postgres branch and nowhere else.
    up_uses = [line.strip() for line in code.splitlines() if "tenant_up_script" in line and "()" not in line]
    assert up_uses, "restore.sh never calls tenant_up_script"
    for line in up_uses:
        assert "postgres" in line or "up=$(tenant_up_script" in line, \
            f"up.sh is reached outside the postgres branch: {line}"
    assert "it holds the generated password" in code, \
        "restore.sh does not say WHY the postgres leg goes through the tenant's launcher"


@pytest.mark.parametrize("script", ["restore.sh", "pre-reboot.sh", "snapshot.sh"])
def test_a_static_ui_never_enters_a_vite_loop(script):
    """A `static` UI is a directory nginx serves: there is no dev server to
    start, stop or probe, and treating one as a port is a timeout for a tenant
    whose UI is perfectly healthy."""
    text = (OPS / script).read_text()
    code = _code(text)
    assert re.search(r'== dev \|\| \$mode == external|dev\|external\)|\("dev", "external"\)', code), \
        f"{script} does not select UIs by ui.mode dev|external"
    # The selection is what matters; saying WHY in the file is what keeps the
    # next editor from "fixing" it by adding every tenant back.
    assert "static" in text, f"{script} says nothing about a static UI"


def test_the_postgres_password_is_never_inlined(restore, pre_reboot):
    """Calling the tenant's generated ``up.sh`` is precisely how its randomly
    generated postgres password stays out of this repo; a reconstruction that
    invented one would put a live credential in git."""
    for name, text in (("restore.sh", restore), ("pre-reboot.sh", pre_reboot)):
        for m in re.finditer(r"POSTGRES_PASSWORD=(\S+)", text):
            assert not re.fullmatch(r"[0-9a-f]{16,}", m.group(1)), (
                f"{name} appears to inline a generated postgres password"
            )
    # And the reconstruction path says so out loud rather than defaulting.
    assert "needs $data/bin/up.sh" in _code(restore), \
        "restore.sh does not refuse to reconstruct a dedicated postgres without its launcher"


# --------------------------------------------------------------------------- #
# The end-to-end proof: run the dry run and read the plan
# --------------------------------------------------------------------------- #

requires_shell = pytest.mark.skipif(
    not (shutil.which("bash") and shutil.which("jq") and shutil.which("ss")),
    reason="needs bash, jq and ss to run the script's own dry run",
)


def _fake_images(tmp_path: Path) -> Path:
    """Empty stand-ins for the SIFs the plan names.

    ``start_instance`` only checks that the image file EXISTS before printing
    the plan; under ``--dry-run`` it is never executed. Pointing the registry
    rows and ``RESTORE_IMG_DIR`` here keeps the dry run off this host's
    ``/rag/apptainer/images`` — absent on a CI runner.
    """
    images = tmp_path / "images"
    images.mkdir(exist_ok=True)
    for name in ("qdrant", "elasticsearch", "neo4j", "postgres", "redis"):
        (images / f"{name}.sif").touch()
    return images


def _env(tmp_path: Path, **extra: str) -> dict[str, str]:
    """The dry run's environment: this test's RUN dir and fake image dir."""
    return dict(os.environ, RUN=str(tmp_path / "run"),
                RESTORE_IMG_DIR=str(_fake_images(tmp_path)), **extra)


def _synthetic_registry(tmp_path: Path) -> Path:
    """A two-tenant registry: one this account owns, one handed over.

    The ports are in the 258xx range on purpose — nothing on any host runs
    there, so a dry run that somehow stopped being dry could not collide with a
    live service.
    """
    reg = {
        "schema_version": 1,
        "display_order": ["alpha", "beta"],
        "tenants": {
            "alpha": {
                "name": "alpha", "manifest_name": "alpha", "owner": "wilke", "state": "active",
                "data_dir": str(tmp_path / "data" / "alpha"),
                "worktree": str(tmp_path / "repos" / "alpha"),
                "python_env": "/rag/envs/ragstack",
                "ports": {"index": 90, "base": 25800, "api": 25800, "qdrant_http": 25801,
                          "qdrant_grpc": 25802, "es_http": 25803, "es_transport": 25804,
                          "pg": 25805},
                "api": {"bind": "127.0.0.1",
                        "pidfile": str(tmp_path / "data" / "alpha" / "api-alpha.pid"),
                        "log": str(tmp_path / "data" / "alpha" / "logs" / "api-alpha.log")},
                "ui": {"mode": "external", "port": 25810, "base": "/ragstack/alpha/ui/"},
                "stores": {
                    "qdrant": {"ownership": "exclusive", "instance": "qdrant-alpha",
                               "sif": str(_fake_images(tmp_path) / "qdrant.sif")},
                    "elasticsearch": {"ownership": "shared", "instance": None},
                    "postgres": {"kind": "sqlite"},
                },
            },
            "beta": {
                "name": "beta", "manifest_name": "beta", "owner": "svcbvbrc", "state": "active",
                "data_dir": str(tmp_path / "data" / "beta"),
                "worktree": str(tmp_path / "repos" / "beta"),
                "ports": {"api": 25820},
                "api": {"bind": "127.0.0.1", "pidfile": "", "log": ""},
                "ui": {"mode": "static", "port": None, "base": "/ragstack/beta/ui/"},
                "stores": {"qdrant": {"ownership": "shared"},
                           "elasticsearch": {"ownership": "shared"},
                           "postgres": {"kind": "sqlite"}},
            },
        },
    }
    path = tmp_path / "registry.json"
    path.write_text(json.dumps(reg))
    (tmp_path / "data" / "alpha" / "config").mkdir(parents=True)
    (tmp_path / "data" / "alpha" / "config" / "tenant.env").write_text("LOG_LEVEL=INFO\n")
    return path


def _dry_run(tmp_path: Path, *args: str) -> subprocess.CompletedProcess[str]:
    registry = _synthetic_registry(tmp_path)
    env = _env(tmp_path, REGISTRY=str(registry))
    return subprocess.run(
        ["bash", str(OPS / "restore.sh"), "--dry-run", *args],
        capture_output=True, text=True, env=env, timeout=120,
    )


@requires_shell
def test_the_dry_run_derives_the_plan_from_the_registry(tmp_path):
    """The proof the string assertions cannot give: a dry run against a registry
    this test wrote produces a plan naming that registry's tenants, ports and
    binds — and skips the handed-over one."""
    out = _dry_run(tmp_path, "--only", "apis,uis")
    text = out.stdout + out.stderr
    assert "alpha" in text, f"the dry run never mentions the registry's tenant:\n{text}"
    assert "25800" in text, f"the API port did not come from the row:\n{text}"
    assert "--host 127.0.0.1" in text, f"the bind did not come from api.bind:\n{text}"
    assert "25810" in text, f"the external UI's port did not come from the row:\n{text}"
    # The handed-over tenant is announced and then left alone.
    assert "handed over to the control plane" in text
    assert "25820" not in text, f"a handed-over tenant's API was planned:\n{text}"


@requires_shell
def test_a_tenant_scoped_dry_run_touches_one_tenant(tmp_path):
    out = _dry_run(tmp_path, "--tenant", "alpha")
    text = out.stdout + out.stderr
    assert "the shared stores are not this tenant's" in text
    assert "25800" in text
    assert "beta" not in text, f"--tenant alpha planned something for beta:\n{text}"


# The heap drift these two tests are about: the row records what the store is
# really running with, ``bin/up.sh`` records what the tenant was provisioned
# with, and they disagree. Planning up.sh's value is the silent halving.
_ROW_HEAP = "1g"
_STALE_HEAP = "512m"


def _heap_registry(tmp_path: Path, owner: str) -> Path:
    """A one-tenant registry with an exclusively-owned elasticsearch leg.

    ``solo`` owns its elasticsearch outright, its row records ``heap: 1g``, and
    its provision-time ``bin/up.sh`` carries a stale ``512m`` — the exact drift
    the ``tenant_up_script`` comment in ``restore.sh`` documents. ``owner``
    selects the branch under test: anything but ``svcbvbrc`` is a tenant this
    account still supervises by hand, ``svcbvbrc`` is one handed over to the
    control plane.

    Everything is synthetic on purpose. This used to read the LIVE registry and
    assert on whatever ``dev``'s row said, so it broke the day ``dev`` was handed
    over to the control plane and ``restore.sh`` — correctly — stopped planning
    its heap at all. A unit test coupled to fleet state re-breaks on every
    handover; the subject here is the script's derivation, not the fleet.

    Ports are in the 258xx range and the instance name is not one any host runs,
    so a dry run that somehow stopped being dry could not collide with a live
    service, and ``start_instance`` cannot short-circuit on an instance that
    happens to be up (it prints "already running — skipping" and no command).
    """
    data = tmp_path / "data" / "solo"
    (data / "bin").mkdir(parents=True)
    up_sh = data / "bin" / "up.sh"
    up_sh.write_text(
        "#!/bin/bash\n"
        "# provision-time launcher — carries the heap the tenant was CREATED with\n"
        f'exec apptainer instance run --env ES_JAVA_OPTS="-Xms{_STALE_HEAP} -Xmx{_STALE_HEAP}" "$@"\n'
    )
    up_sh.chmod(0o755)
    # start_instance only checks that the image file EXISTS before printing the
    # plan; it is never executed under --dry-run.
    sif = tmp_path / "elasticsearch.sif"
    sif.write_text("")

    reg = {
        "schema_version": 1,
        "display_order": ["solo"],
        "tenants": {
            "solo": {
                "name": "solo", "manifest_name": "solo", "owner": owner, "state": "active",
                "data_dir": str(data),
                "worktree": str(tmp_path / "repos" / "solo"),
                "python_env": "/rag/envs/ragstack",
                "ports": {"index": 91, "base": 25840, "api": 25840,
                          "es_http": 25843, "es_transport": 25844},
                "api": {"bind": "127.0.0.1", "pidfile": "", "log": ""},
                "ui": {"mode": "static", "port": None, "base": "/ragstack/solo/ui/"},
                "stores": {
                    "qdrant": {"ownership": "shared", "instance": None},
                    "elasticsearch": {"ownership": "exclusive",
                                      "instance": "elasticsearch-unittest",
                                      "sif": str(sif),
                                      "heap": _ROW_HEAP},
                    "postgres": {"kind": "sqlite"},
                },
            },
        },
    }
    path = tmp_path / "registry.json"
    path.write_text(json.dumps(reg))
    return path


def _stores_dry_run(registry: Path, tmp_path: Path) -> str:
    env = _env(tmp_path, REGISTRY=str(registry))
    out = subprocess.run(
        ["bash", str(OPS / "restore.sh"), "--dry-run", "--tenant", "solo", "--only", "stores"],
        capture_output=True, text=True, env=env, timeout=120,
    )
    # The dry run prints the argv through printf %q, so a value with a space in
    # it comes out escaped (`-Xms1g\ -Xmx1g`). Unescape before matching: the
    # assertion is about the VALUE, not about how the preview quotes it.
    return (out.stdout + out.stderr).replace("\\ ", " ")


@requires_shell
def test_a_supervised_tenants_dry_run_plans_the_rows_heap_not_up_shs(tmp_path):
    """A tenant this account still supervises: the plan comes from the row.

    The row says 1g and ``bin/up.sh`` says 512m. The dry run must plan the row's
    value — planning up.sh's would quietly halve the heap of a store that came
    back after a reboot.
    """
    text = _stores_dry_run(_heap_registry(tmp_path, owner="wilke"), tmp_path)
    assert f"-Xms{_ROW_HEAP} -Xmx{_ROW_HEAP}" in text, (
        f"the dry run does not plan the row's heap ({_ROW_HEAP}):\n{text}"
    )
    # And the provision-time value is nowhere near it. up.sh is not even invoked
    # for this leg: it is the postgres launcher only (it holds that role's
    # generated password), and using it for elasticsearch is what would bring
    # the stale value back.
    assert re.search(rf"-Xmx{_STALE_HEAP}\b", text) is None, (
        f"the dry run planned up.sh's stale heap {_STALE_HEAP} "
        f"instead of the row's {_ROW_HEAP}:\n{text}"
    )
    assert "bin/up.sh" not in text, (
        f"the elasticsearch leg was planned through the provision-time up.sh:\n{text}"
    )
    # The instance, the image and the ports come from the row too.
    assert "elasticsearch-unittest" in text, text
    assert "25843" in text and "25844" in text, text


def _with_store_bind(registry: Path, bind: str | None) -> Path:
    reg = json.loads(registry.read_text())
    if bind is not None:
        reg["tenants"]["solo"]["stores"]["bind"] = bind
    registry.write_text(json.dumps(reg))
    return registry


@requires_shell
@pytest.mark.parametrize("bind, want", [(None, "_local_"), ("loopback", "_local_"), ("all", "0.0.0.0")])
def test_a_supervised_tenants_es_listens_where_stores_bind_says(tmp_path, bind, want):
    """GHSA-w4w3-v9g6-hx87: the hand-start path renders the same listen address
    as render.StoreArgv — loopback unless the row says ``stores.bind: all``."""
    registry = _with_store_bind(_heap_registry(tmp_path, owner="wilke"), bind)
    text = _stores_dry_run(registry, tmp_path)
    assert f"-Enetwork.host={want}" in text, text
    assert text.count("-Enetwork.host=") == 1, text


@requires_shell
def test_an_unknown_stores_bind_starts_nothing(tmp_path):
    registry = _with_store_bind(_heap_registry(tmp_path, owner="wilke"), "public")
    text = _stores_dry_run(registry, tmp_path)
    assert "stores.bind is not loopback|all" in text, text
    assert "-Enetwork.host=" not in text, text


@requires_shell
def test_a_supervised_tenants_qdrant_listens_on_loopback(tmp_path):
    out = _dry_run(tmp_path, "--tenant", "alpha", "--only", "stores")
    text = out.stdout + out.stderr
    assert "QDRANT__SERVICE__HOST=127.0.0.1" in text, text


@requires_shell
def test_a_handed_over_tenants_dry_run_plans_no_heap_at_all(tmp_path):
    """The same row, owned by the control plane: nothing of it is planned.

    ``owner: svcbvbrc`` means svcbvbrc's ``@reboot`` line starts it. Planning its
    store here would put two starters on one port — so the heap, the instance and
    the ports must all be absent, and the run must still succeed.
    """
    text = _stores_dry_run(_heap_registry(tmp_path, owner="svcbvbrc"), tmp_path)
    assert "handed over" in text, text
    assert f"-Xmx{_ROW_HEAP}" not in text, (
        f"a handed-over tenant's heap was planned:\n{text}"
    )
    assert "elasticsearch-unittest" not in text, (
        f"a handed-over tenant's store instance was planned:\n{text}"
    )
    assert "25843" not in text and "25844" not in text, (
        f"a handed-over tenant's store ports were planned:\n{text}"
    )


@requires_shell
def test_a_handed_over_tenant_is_not_a_failure(tmp_path):
    """``--tenant`` naming a row the control plane owns is the system working:
    the script says so and exits 0. Only a name nobody knows is a failure."""
    registry = _synthetic_registry(tmp_path)
    env = _env(tmp_path, REGISTRY=str(registry))
    out = subprocess.run(
        ["bash", str(OPS / "restore.sh"), "--dry-run", "--tenant", "beta"],
        capture_output=True, text=True, env=env, timeout=120,
    )
    text = out.stdout + out.stderr
    assert "handed over" in text, text
    assert out.returncode == 0, f"a handed-over tenant failed the run:\n{text}"

    stop = subprocess.run(
        ["bash", str(OPS / "pre-reboot.sh"), "--dry-run", "--tenant", "beta"],
        capture_output=True, text=True, env=env, timeout=120,
    )
    assert stop.returncode == 0, stop.stdout + stop.stderr
    assert "nothing for this script to stop" in stop.stdout + stop.stderr


@requires_shell
def test_pre_reboot_reports_a_refusal_as_a_failure(tmp_path):
    """A pre-reboot that reported success over a REFUSAL would be a reboot taken
    with a tenant still writing. An unknown --tenant is the cheapest way to
    reach a non-zero exit without signalling anything."""
    registry = _synthetic_registry(tmp_path)
    env = _env(tmp_path, REGISTRY=str(registry))
    out = subprocess.run(
        ["bash", str(OPS / "pre-reboot.sh"), "--dry-run", "--tenant", "nosuch"],
        capture_output=True, text=True, env=env, timeout=120,
    )
    assert out.returncode != 0, out.stdout + out.stderr
    assert "no registry row for 'nosuch'" in out.stdout + out.stderr
    # And the refusal path itself is wired: the API stop returns non-zero and
    # the tenant-scoped run propagates it.
    code = _code((OPS / "pre-reboot.sh").read_text())
    assert "stop_tenant_api \"$TENANT\" || trc=1" in code, \
        "a refused API stop does not reach the exit status"
    assert "exit $trc" in code, "the tenant-scoped path does not propagate its failures"


@requires_shell
def test_an_unknown_tenant_is_a_refusal_not_a_silent_no_op(tmp_path):
    out = _dry_run(tmp_path, "--tenant", "nosuch")
    assert "no registry row for 'nosuch'" in out.stdout + out.stderr
    assert out.returncode != 0, "a --tenant that matched nothing exited 0"


@requires_shell
def test_a_tenant_mid_handover_is_skipped_by_a_fleet_run_and_started_by_name(tmp_path):
    """``state: handover`` is the window between the release and the take: the
    owner has stopped the tenant and the service account has not yet started it.

    A fleet-wide boot must not start it — that would put a second copy on the
    port the take is about to bind — and an operator who NAMES it must get it
    back, because ``restore.sh --tenant <n>`` is the documented way out of a
    handover that did not convince.
    """
    registry = _synthetic_registry(tmp_path)
    doc = json.loads(registry.read_text())
    doc["tenants"]["alpha"]["state"] = "handover"
    registry.write_text(json.dumps(doc))
    env = _env(tmp_path, REGISTRY=str(registry))

    # Fleet-wide (no --tenant), narrowed to the three groups a tenant is made
    # of: preflight and the host groups check this host's mounts, GPUs and
    # remote model endpoints, which is not what this test is about and which a
    # CI runner does not have.
    fleet = subprocess.run(
        ["bash", str(OPS / "restore.sh"), "--dry-run", "--only", "stores,apis,uis"],
        capture_output=True, text=True, env=env, timeout=120,
    )
    text = fleet.stdout + fleet.stderr
    assert fleet.returncode == 0, text
    assert "mid-handover" in text, text
    assert "NOT started by a fleet-wide run" in text, text
    assert "uvicorn" not in text.split("mid-handover")[-1].split("alpha")[0], text

    named = subprocess.run(
        ["bash", str(OPS / "restore.sh"), "--dry-run", "--tenant", "alpha"],
        capture_output=True, text=True, env=env, timeout=120,
    )
    named_text = named.stdout + named.stderr
    assert named.returncode == 0, named_text
    assert "starting it anyway because you named it" in named_text, named_text
    # And it really does plan the tenant rather than only talking about it.
    assert "25800" in named_text, named_text
    assert "--abandon" in named_text, "the way back does not say how to make the row agree"


# --------------------------------------------------------------------------- #
# stores.qdrant.data_dir and the shared qdrant dirs (PR1 of the per-qdrant
# host data dir). The plan is read off the dry run's printf %q argv, with a
# stub `apptainer` first on PATH that lists no instances — so `start_instance`
# never short-circuits on a store this host happens to be running and the
# shared qdrant/qdrant2 binds are always printed.
# --------------------------------------------------------------------------- #

def _qdrant_registry(tmp_path: Path, data_dir: str | None, postgres_local: bool = False) -> Path:
    data = tmp_path / "data" / "qd"
    qdrant: dict[str, object] = {"ownership": "exclusive", "instance": "qdrant-unittest",
                                 "sif": str(_fake_images(tmp_path) / "qdrant.sif")}
    if data_dir is not None:
        qdrant["data_dir"] = data_dir
    reg = {
        "schema_version": 1,
        "display_order": ["qd"],
        "tenants": {
            "qd": {
                "name": "qd", "manifest_name": "qd", "owner": "wilke", "state": "active",
                "data_dir": str(data),
                "worktree": str(tmp_path / "repos" / "qd"),
                "python_env": "/rag/envs/ragstack",
                "ports": {"index": 92, "base": 25860, "api": 25860, "qdrant_http": 25861,
                          "qdrant_grpc": 25862, "es_http": 25863, "es_transport": 25864},
                "api": {"bind": "127.0.0.1", "pidfile": "", "log": ""},
                "ui": {"mode": "static", "port": None, "base": "/ragstack/qd/ui/"},
                "stores": {"qdrant": qdrant,
                           "elasticsearch": {"ownership": "shared", "instance": None},
                           "postgres": ({"kind": "local", "instance": "postgres-unittest",
                                         "port": 25865} if postgres_local else {"kind": "sqlite"})},
            },
        },
    }
    path = tmp_path / "registry.json"
    path.write_text(json.dumps(reg))
    return path


def _stores_env(tmp_path: Path, text: str, mode: int = 0o600) -> Path:
    path = tmp_path / "stores.env"
    path.write_text(text)
    path.chmod(mode)
    return path


def _qdrant_dry_run(tmp_path: Path, registry: Path, *args: str,
                    stores_env: str | None = None, extra_env: dict[str, str] | None = None
                    ) -> subprocess.CompletedProcess[str]:
    stub = tmp_path / "stub-bin"
    stub.mkdir(exist_ok=True)
    fake = stub / "apptainer"
    fake.write_text('#!/bin/sh\necho "INSTANCE NAME    PID    IP    IMAGE"\n')
    fake.chmod(0o755)
    env = _env(tmp_path, REGISTRY=str(registry),
               PATH=f"{stub}:{os.environ.get('PATH', '')}",
               STORES_ENV=stores_env or str(tmp_path / "no-stores.env"))
    env.pop("SHARED_QDRANT_DIR", None)
    env.pop("SHARED_QDRANT2_DIR", None)
    env.update(extra_env or {})
    return subprocess.run(
        ["bash", str(OPS / "restore.sh"), "--dry-run", "--only", "stores", *args],
        capture_output=True, text=True, env=env, timeout=120,
    )


def _binds(text: str, instance: str) -> list[str]:
    """The --bind values of the dry-run argv that starts ``instance``."""
    for line in text.splitlines():
        words = line.split()
        if words[:3] == ["apptainer", "instance", "run"] and instance in words:
            return [words[i + 1] for i, w in enumerate(words) if w == "--bind"]
    raise AssertionError(f"no apptainer instance run for {instance} in:\n{text}")


@requires_shell
def test_a_tenant_qdrant_binds_the_default_dir_without_data_dir(tmp_path):
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, None), "--tenant", "qd")
    text = out.stdout + out.stderr
    data = tmp_path / "data" / "qd"
    assert _binds(text, "qdrant-unittest") == [
        f"{data}/qdrant/storage:/qdrant/storage",
        f"{data}/qdrant/snapshots:/qdrant/snapshots",
    ], text


@requires_shell
def test_a_tenant_qdrant_binds_the_rows_data_dir(tmp_path):
    qdir = tmp_path / "store2" / "qdrant" / "qd"
    (qdir / "storage").mkdir(parents=True)
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, str(qdir)), "--tenant", "qd")
    text = out.stdout + out.stderr
    assert _binds(text, "qdrant-unittest") == [
        f"{qdir}/storage:/qdrant/storage",
        f"{qdir}/snapshots:/qdrant/snapshots",
    ], text
    assert "/data/qd/qdrant/" not in text, text


@requires_shell
@pytest.mark.parametrize("shape", ["missing", "symlink"])
def test_a_moved_qdrant_dir_that_is_not_a_real_directory_is_refused(tmp_path, shape):
    qdir = tmp_path / "store2" / "qdrant" / "qd"
    qdir.mkdir(parents=True)
    if shape == "symlink":
        real = tmp_path / "elsewhere"
        real.mkdir()
        (qdir / "storage").symlink_to(real)
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, str(qdir)), "--tenant", "qd")
    text = out.stdout + out.stderr
    assert out.returncode != 0, f"a {shape} qdrant storage dir was not a failure:\n{text}"
    assert f"qdrant data_dir {qdir}" in text and "qdrant-unittest NOT started" in text, text
    assert "[qdrant-unittest] apptainer instance run" not in text, text


@requires_shell
def test_the_shared_qdrant_dirs_default_to_the_historical_paths(tmp_path):
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, None))
    text = out.stdout + out.stderr
    assert _binds(text, "qdrant")[:2] == [
        "/rag/data/qdrant/storage:/qdrant/storage",
        "/rag/data/qdrant/snapshots:/qdrant/snapshots",
    ], text
    assert _binds(text, "qdrant2") == [
        "/rag/data/qdrant2/storage:/qdrant/storage",
        "/rag/data/qdrant2/snapshots:/qdrant/snapshots",
    ], text


@requires_shell
def test_the_shared_qdrant_dirs_come_from_stores_env_and_the_environment_wins(tmp_path):
    marker = tmp_path / "SOURCED"
    stores_env = tmp_path / "stores.env"
    stores_env.write_text(
        "# shared store dirs\n"
        "\n"
        "SHARED_QDRANT_DIR=/data2/qdrant\n"
        'SHARED_QDRANT2_DIR="/data3/qdrant2"\n'
        # Parsed, never sourced: this line would create the marker if it ran.
        f"UNRELATED=$(touch {marker})\n"
    )
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, None), stores_env=str(stores_env))
    text = out.stdout + out.stderr
    assert _binds(text, "qdrant")[:2] == [
        "/data2/qdrant/storage:/qdrant/storage", "/data2/qdrant/snapshots:/qdrant/snapshots"], text
    assert _binds(text, "qdrant2") == [
        "/data3/qdrant2/storage:/qdrant/storage", "/data3/qdrant2/snapshots:/qdrant/snapshots"], text
    assert not marker.exists(), "stores.env was SOURCED: a command substitution in it ran"

    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, None), stores_env=str(stores_env),
                          extra_env={"SHARED_QDRANT_DIR": "/env/qdrant"})
    text = out.stdout + out.stderr
    assert _binds(text, "qdrant")[:2] == [
        "/env/qdrant/storage:/qdrant/storage", "/env/qdrant/snapshots:/qdrant/snapshots"], text
    assert _binds(text, "qdrant2")[0] == "/data3/qdrant2/storage:/qdrant/storage", text


@requires_shell
@pytest.mark.parametrize("line", ["SHARED_QDRANT_DIR=relative/qdrant", "not a key value line",
                                  "SHARED_QDRANT_DIR=/data2/$(id)"])
def test_a_bad_stores_env_stops_the_run(tmp_path, line):
    stores_env = tmp_path / "stores.env"
    stores_env.write_text(line + "\n")
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, None), stores_env=str(stores_env))
    assert out.returncode != 0 and "refusing to start" in out.stderr, out.stdout + out.stderr
    assert "apptainer instance run" not in out.stdout, out.stdout


def test_restore_never_sources_stores_env(restore):
    code = _code(restore)
    assert "STORES_ENV=${STORES_ENV:-/rag/config/stores.env}" in code
    assert not re.search(r'(^|[;&|\s])(source|\.)\s+"?\$\{?STORES_ENV', code, re.M), \
        "restore.sh sources stores.env; it must parse it"


_CURRENT_BINDS = (
    '    --bind "$QDIR/storage:/qdrant/storage" \\\n'
    '    --bind "$QDIR/snapshots:/qdrant/snapshots" \\\n'
)


@requires_shell
@pytest.mark.parametrize("case, refused", [
    ("default dir", True),          # the provision-time launcher
    ("braced default", True),       # ${TDIR}/qdrant — a blacklist on $TDIR/qdrant misses it
    ("literal path", True),         # the default dir spelled out
    ("previous move", True),        # a QDIR launcher rendered for an EARLIER data_dir
    ("comment QDIR", True),         # QDIR only in a comment, stale $TDIR/qdrant binds
    ("comment QDIR, current binds", True),  # QDIR never set: "$QDIR/storage" would be /storage
    ("stale binds", True),          # exact QDIR line, but the binds still use $TDIR/qdrant
    ("bind substring", True),       # the bind text inside a longer (comment) line only
    ("comment mention", False),     # current launcher whose comment names $TDIR/qdrant
    ("current", False),             # regenerated for the row's current dir
])
def test_a_moved_row_runs_only_the_up_sh_rendered_for_its_current_dir(tmp_path, case, refused):
    """The postgres leg is started through the tenant's up.sh (it holds the
    password). On a row that moved its qdrant, only an up.sh that carries
    exactly what render.UpSh emits for the CURRENT dir (QDIR="<dir>" and both
    "$QDIR/..." binds) is run; anything else would bring qdrant up on the wrong
    directory whenever the moved leg did not start."""
    qdir = tmp_path / "store2" / "qdrant" / "qd"
    (qdir / "storage").mkdir(parents=True)
    data = tmp_path / "data" / "qd"
    body = {
        "default dir": '    --bind "$TDIR/qdrant/storage:/qdrant/storage" \\\n',
        "braced default": '    --bind "${TDIR}/qdrant/storage:/qdrant/storage" \\\n',
        "literal path": f'    --bind "{data}/qdrant/storage:/qdrant/storage" \\\n',
        "previous move": f'QDIR="{tmp_path}/old-store/qdrant/qd"\n' + _CURRENT_BINDS,
        "comment QDIR": f'# QDIR="{qdir}"\n'
                        '    --bind "$TDIR/qdrant/storage:/qdrant/storage" \\\n'
                        '    --bind "$TDIR/qdrant/snapshots:/qdrant/snapshots" \\\n',
        "comment QDIR, current binds": f'# QDIR="{qdir}"\n' + _CURRENT_BINDS,
        "stale binds": f'QDIR="{qdir}"\n'
                       '    --bind "$TDIR/qdrant/storage:/qdrant/storage" \\\n'
                       '    --bind "$TDIR/qdrant/snapshots:/qdrant/snapshots" \\\n',
        "bind substring": f'QDIR="{qdir}"\n'
                          '# --bind "$QDIR/storage:/qdrant/storage" --bind "$QDIR/snapshots:/qdrant/snapshots"\n'
                          '    --bind "$TDIR/qdrant/storage:/qdrant/storage" \\\n',
        "comment mention": f'# was: $TDIR/qdrant/storage\nQDIR="{qdir}"\n' + _CURRENT_BINDS,
        "current": f'QDIR="{qdir}"\n' + _CURRENT_BINDS,
    }[case]
    bin_dir = data / "bin"
    bin_dir.mkdir(parents=True)
    up = bin_dir / "up.sh"
    up.write_text(f'#!/bin/bash\nTDIR="{data}"\n{body}')
    up.chmod(0o755)
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, str(qdir), postgres_local=True),
                          "--tenant", "qd")
    text = out.stdout + out.stderr
    if refused:
        assert out.returncode != 0, text
        assert "postgres postgres-unittest (:25865) NOT started" in text, text
        assert "ragstack-ctl render up-sh qd --store postgres-local" in text, text
        assert "<GENERATED:PG_PASSWORD>" in text and "Do NOT re-run new-tenant.sh" in text, text
        assert "via " + str(up) not in text, f"a stale up.sh was planned:\n{text}"
    else:
        assert "via " + str(up) in text, text
        assert "NOT started" not in text, text


@requires_shell
def test_a_row_without_data_dir_still_runs_its_up_sh_for_postgres(tmp_path):
    bin_dir = tmp_path / "data" / "qd" / "bin"
    bin_dir.mkdir(parents=True)
    up = bin_dir / "up.sh"
    up.write_text('#!/bin/bash\napptainer instance run --bind "$TDIR/qdrant/storage:/qdrant/storage"\n')
    up.chmod(0o755)
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, None, postgres_local=True), "--tenant", "qd")
    text = out.stdout + out.stderr
    assert "via " + str(up) in text and "still binds" not in text, text


@requires_shell
@pytest.mark.parametrize("bad, why", [("relative/qd", "is not an absolute path"),
                                      ("/store2/q d", "is not an absolute path"),
                                      ("/store2/../qd", "'..' segment"),
                                      ("/store2/qd/..", "'..' segment")])
def test_a_malformed_registry_data_dir_is_refused(tmp_path, bad, why):
    if ".." in bad:
        # Make the target real, so only the '..' rule can refuse it.
        (tmp_path / "qd" / "storage").mkdir(parents=True)
        bad = str(tmp_path / bad.lstrip("/"))
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, bad), "--tenant", "qd")
    text = out.stdout + out.stderr
    assert out.returncode != 0 and why in text, text
    assert "[qdrant-unittest] apptainer instance run" not in text, text


@requires_shell
def test_a_moved_qdrant_dir_that_is_itself_a_symlink_is_refused(tmp_path):
    real = tmp_path / "real-qdir"
    (real / "storage").mkdir(parents=True)
    link = tmp_path / "qdir-link"
    link.symlink_to(real)
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, str(link)), "--tenant", "qd")
    text = out.stdout + out.stderr
    assert out.returncode != 0 and "qdrant-unittest NOT started" in text, text


@requires_shell
@pytest.mark.parametrize("mode", [0o620, 0o602, 0o666])
def test_a_group_or_world_writable_stores_env_is_refused(tmp_path, mode):
    env = _stores_env(tmp_path, "SHARED_QDRANT_DIR=/data2/qdrant\n", mode)
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, None), stores_env=str(env))
    assert out.returncode == 2 and "writable" in out.stderr and "refusing to start" in out.stderr, \
        out.stdout + out.stderr
    assert "apptainer instance run" not in out.stdout


@requires_shell
def test_a_stores_env_owned_by_someone_else_is_refused(tmp_path):
    """chown needs root here, so a stub `stat` first on PATH reports the file
    as owned by uid 4242; the real one answers every other question."""
    env = _stores_env(tmp_path, "SHARED_QDRANT_DIR=/data2/qdrant\n", 0o600)
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, None), stores_env=str(env))
    assert out.returncode == 0 and "/data2/qdrant/storage:/qdrant/storage" in out.stdout, out.stdout + out.stderr

    stub = tmp_path / "stub-bin"
    real_stat = shutil.which("stat")
    (stub / "stat").write_text(
        '#!/bin/sh\ncase "$*" in *%u*) echo 4242 ;; *) exec ' + str(real_stat) + ' "$@" ;; esac\n')
    (stub / "stat").chmod(0o755)
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, None), stores_env=str(env))
    assert out.returncode == 2 and "owned by uid 4242" in out.stderr, out.stdout + out.stderr
    assert "apptainer instance run" not in out.stdout


@requires_shell
@pytest.mark.parametrize("shape", ["directory", "symlink", "unreadable"])
def test_a_stores_env_that_is_not_a_regular_readable_file_is_refused(tmp_path, shape):
    path = tmp_path / "stores.env"
    if shape == "directory":
        path.mkdir()
    elif shape == "symlink":
        target = _stores_env(tmp_path, "SHARED_QDRANT_DIR=/data2/qdrant\n")
        target.rename(tmp_path / "real.env")
        path.symlink_to(tmp_path / "real.env")
    else:
        if os.geteuid() == 0:
            pytest.skip("root reads a 0000 file")
        _stores_env(tmp_path, "SHARED_QDRANT_DIR=/data2/qdrant\n", 0o000)
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, None), stores_env=str(path))
    assert out.returncode == 2 and "not a regular readable file" in out.stderr, out.stdout + out.stderr


@requires_shell
def test_help_does_not_depend_on_stores_env(tmp_path):
    env_file = _stores_env(tmp_path, "garbage line\n")
    env = dict(os.environ, STORES_ENV=str(env_file), RUN=str(tmp_path / "run"))
    out = subprocess.run(["bash", str(OPS / "restore.sh"), "--help"],
                         capture_output=True, text=True, env=env, timeout=60)
    assert out.returncode == 0 and "restore.sh" in out.stdout, out.stdout + out.stderr


@requires_shell
def test_restore_accepts_exactly_what_the_go_renderer_emits_for_a_moved_dir(tmp_path):
    """The positive match in restore.sh is tied to render.UpSh: the Go golden
    for a moved qdrant (its QDIR repointed at this test's dir) must be the
    up.sh restore.sh runs."""
    golden = (Path(__file__).resolve().parents[3] / "go" / "internal" / "ctl" / "render" / "testdata"
              / "golden" / "up.sh.qdrant-data-dir").read_text()
    assert 'QDIR="/data2/qdrant/sandbox"\n' in golden
    qdir = tmp_path / "store2" / "qdrant" / "qd"
    (qdir / "storage").mkdir(parents=True)
    bin_dir = tmp_path / "data" / "qd" / "bin"
    bin_dir.mkdir(parents=True)
    up = bin_dir / "up.sh"
    up.write_text(golden.replace('QDIR="/data2/qdrant/sandbox"', f'QDIR="{qdir}"'))
    up.chmod(0o755)
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, str(qdir), postgres_local=True),
                          "--tenant", "qd")
    text = out.stdout + out.stderr
    assert "via " + str(up) in text and "NOT started" not in text, text


@requires_shell
def test_a_refused_moved_qdrant_keeps_postgres_down_even_with_a_current_up_sh(tmp_path):
    """When the moved qdrant leg itself is refused (here: a symlinked
    storage/), up.sh is not run for postgres either — even one rendered for the
    current dir, because it would start qdrant on the refused path."""
    qdir = tmp_path / "store2" / "qdrant" / "qd"
    qdir.mkdir(parents=True)
    real = tmp_path / "elsewhere"
    real.mkdir()
    (qdir / "storage").symlink_to(real)
    bin_dir = tmp_path / "data" / "qd" / "bin"
    bin_dir.mkdir(parents=True)
    up = bin_dir / "up.sh"
    up.write_text(f'#!/bin/bash\nQDIR="{qdir}"\n' + _CURRENT_BINDS)
    up.chmod(0o755)
    out = _qdrant_dry_run(tmp_path, _qdrant_registry(tmp_path, str(qdir), postgres_local=True),
                          "--tenant", "qd")
    text = out.stdout + out.stderr
    assert out.returncode != 0, text
    assert "qdrant-unittest NOT started" in text, text
    assert "postgres postgres-unittest (:25865) NOT started: the moved qdrant leg did not start" in text, text
    assert "via " + str(up) not in text, text
