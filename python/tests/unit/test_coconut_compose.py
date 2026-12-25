"""ops/coconut/compose.yaml and compose_tool.py, and the two reboot scripts that
read it.

compose.yaml DESCRIBES every service on coconut; nothing executes it. Since
2026-12-10 restore.sh takes the SFR ports/GPUs, the GoWe worker counts and the
Shock desired state from it, and pre-reboot.sh the SFR ports and the GoWe
workers' grace periods — always with a built-in fallback, because a file that
cannot be read must never abort a restore or a pre-reboot stop.

The tool tests import compose_tool.py and call ``main()`` with faked probes,
so they need neither the live services nor the network. The shell tests run
the scripts' own ``--dry-run`` against fixture files with stub ``ss`` and
``apptainer`` first on PATH (nothing listens, no instance exists), so the plan
they print does not depend on what this host happens to be running.
"""
from __future__ import annotations

import importlib.util
import json
import os
import re
import shutil
import subprocess
import sys
from pathlib import Path

import pytest

OPS = Path(__file__).resolve().parents[3] / "ops" / "coconut"
REAL = OPS / "compose.yaml"

yaml = pytest.importorskip("yaml")


def _load_tool():
    spec = importlib.util.spec_from_file_location("compose_tool", OPS / "compose_tool.py")
    mod = importlib.util.module_from_spec(spec)
    assert spec.loader is not None
    sys.modules["compose_tool"] = mod
    spec.loader.exec_module(mod)
    return mod


ct = _load_tool()


def run(capsys, *argv: str, probes=None) -> tuple[int, str, str]:
    rc = ct.main(list(argv), probes=probes)
    out = capsys.readouterr()
    return rc, out.out, out.err


FIXTURE = """
name: fixture
services:
  store:
    image: example/store:1
    expose: ["25901"]
    x-health: { url: "http://127.0.0.1:25901/ok", expect: 200 }
  api:
    image: example/api:1
    expose: ["25902"]
    depends_on: { store: { condition: service_healthy } }
    x-health: { port: 25902 }
    x-gpu: 3
  spare:
    image: example/spare:1
    expose: ["25903"]
    x-desired: stopped
    x-health: { port: 25903 }
  optional:
    image: example/opt:1
    expose: ["25904"]
    x-fatal: false
    x-health: { port: 25904 }
x-host-services:
  sfr-9101:
    expose: ["9101"]
    x-gpu: 3
    environment: { CUDA_VISIBLE_DEVICES: "3" }
    x-health: { url: "http://127.0.0.1:9101/v1/models" }
  sfr-9102:
    expose: ["9102"]
    x-gpu: 4
    x-desired: stopped
    x-health: { url: "http://127.0.0.1:9102/v1/models" }
  server:
    expose: ["25905"]
    depends_on: [store]
    x-stop-after: [gowe-workers-alpha, gowe-workers-beta]
    x-health: { port: 25905 }
  gowe-workers-alpha:
    x-workers: { count: 3, group: alpha }
    stop_grace_period: 45s
    x-health: { process: ["./bin/gowe-worker", "--group alpha "] }
  gowe-workers-beta:
    x-workers: { count: 2, group: default }
    stop_grace_period: 10m30s
    x-health: { process: ["./bin/gowe-worker", "--name cpu-"] }
  shock:
    x-desired: stopped
    expose: ["25907"]
    x-health: { port: 25907 }
x-external-services:
  far:
    x-desired: external
    x-health: { url: "http://far.example:8100/healthz", expect: 200 }
x-check:
  ignore-ports: [25990]
  ignore-port-ranges: ["25950-25960"]
"""


@pytest.fixture
def fixture_file(tmp_path: Path) -> Path:
    p = tmp_path / "compose.yaml"
    p.write_text(FIXTURE)
    return p


# --------------------------------------------------------------------------- #
# validate / list / get / order
# --------------------------------------------------------------------------- #

def test_the_real_file_validates(capsys):
    rc, out, _ = run(capsys, "--file", str(REAL), "validate")
    assert rc == 0, out


def test_the_real_file_carries_todays_facts(capsys):
    """The facts restore.sh and pre-reboot.sh now take from the file."""
    rc, out, _ = run(capsys, "--file", str(REAL), "list", "--section", "host",
                     "--desired", "running", "--match", "sfr-*", "--field", "port", "--field", "x-gpu")
    assert rc == 0
    assert out.split("\n")[:-1] == ["9001 0", "9002 1"], out
    rc, out, _ = run(capsys, "--file", str(REAL), "list", "--match", "gowe-worker*",
                     "--field", "x-workers.group,x-workers.count")
    groups = dict(line.split() for line in out.strip().splitlines())
    assert groups == {"default": "11", "ragstack-hackathon": "4", "ragstack-dev": "2",
                      "model-router": "1"}
    assert sum(map(int, groups.values())) == 18
    rc, out, _ = run(capsys, "--file", str(REAL), "get", "gowe-worker-model-router", "stop_grace_period")
    assert out.strip() == "630s"
    rc, out, _ = run(capsys, "--file", str(REAL), "list", "--section", "external", "--field", "name,desired")
    assert "model-router external" in out and "nemotron-rerank external" in out


def test_validate_passes_on_the_fixture(capsys, fixture_file):
    rc, out, _ = run(capsys, "--file", str(fixture_file), "validate")
    assert rc == 0, out


@pytest.mark.parametrize("mutate, needle", [
    (lambda d: d["services"]["store"].pop("image"), "has no image"),
    (lambda d: d["services"]["api"].update({"expose": ["25901"]}), "port 25901"),
    (lambda d: d["services"]["api"].update({"depends_on": ["nosuch"]}), "depends_on 'nosuch'"),
    (lambda d: d["x-host-services"]["server"].update({"x-stop-after": ["ghost"]}), "x-stop-after 'ghost'"),
    (lambda d: d["services"]["api"].update({"x-desired": "maybe"}), "x-desired 'maybe'"),
    (lambda d: d["services"]["api"].update({"x-desired": "external"}), "x-external-services only"),
    (lambda d: d["services"]["api"].update({"x-health": {"port": 1, "url": "http://x"}}), "exactly one"),
    (lambda d: d["services"]["api"].update({"x-health": {"port": "abc"}}), "not a port number"),
    (lambda d: d["services"]["api"].update({"x-health": {"process": []}}), "x-health.process"),
    (lambda d: d["x-host-services"]["sfr-9101"].update({"x-gpu": 5}), "disagrees with CUDA_VISIBLE_DEVICES"),
    (lambda d: d["x-host-services"]["gowe-workers-alpha"].update({"x-workers": {"count": "3"}}), "x-workers"),
    (lambda d: d["x-host-services"]["gowe-workers-alpha"].update({"stop_grace_period": "soon"}), "not a duration"),
    (lambda d: d["services"]["store"].update({"depends_on": ["api"]}), "dependency cycle"),
])
def test_validate_reports_problems(capsys, tmp_path, mutate, needle):
    doc = yaml.safe_load(FIXTURE)
    mutate(doc)
    p = tmp_path / "bad.yaml"
    p.write_text(yaml.safe_dump(doc))
    rc, out, _ = run(capsys, "--file", str(p), "validate")
    assert rc == 1
    assert needle in out, out


def test_a_desired_stopped_entry_may_share_a_port(capsys, tmp_path):
    """Duplicate ports only matter among entries meant to run."""
    doc = yaml.safe_load(FIXTURE)
    doc["services"]["spare"]["expose"] = ["25901"]
    p = tmp_path / "ok.yaml"
    p.write_text(yaml.safe_dump(doc))
    assert run(capsys, "--file", str(p), "validate")[0] == 0


@pytest.mark.parametrize("text", ["services: [unclosed", "just a string", "x-host-services: {}\n"])
def test_a_malformed_file_is_exit_2(capsys, tmp_path, text):
    p = tmp_path / "broken.yaml"
    p.write_text(text)
    for cmd in (["validate"], ["list"], ["order", "start"], ["check"]):
        rc, _, err = run(capsys, "--file", str(p), *cmd)
        assert rc == 2, (cmd, err)
        assert "compose_tool:" in err


def test_a_missing_file_and_bad_usage_are_exit_2(capsys, tmp_path):
    assert run(capsys, "--file", str(tmp_path / "nope.yaml"), "validate")[0] == 2
    assert run(capsys, "--file", str(REAL), "frobnicate")[0] == 2
    assert run(capsys, "--file", str(REAL), "order", "sideways")[0] == 2


def test_list_filters_and_pseudo_fields(capsys, fixture_file):
    rc, out, _ = run(capsys, "--file", str(fixture_file), "list", "--section", "host",
                     "--desired", "running", "--match", "sfr-*", "--field", "port", "--field", "x-gpu")
    assert (rc, out) == (0, "9101 3\n")
    rc, out, _ = run(capsys, "--file", str(fixture_file), "list", "--section", "services",
                     "--field", "name,desired,ports,x-gpu")
    assert out.splitlines() == ["store running 25901 -", "api running 25902 3",
                                "spare stopped 25903 -", "optional running 25904 -"]
    rc, out, _ = run(capsys, "--file", str(fixture_file), "list", "--match", "gowe-workers-*",
                     "--field", "x-workers.group", "--field", "stop_grace_period")
    assert out.splitlines() == ["alpha 45s", "default 10m30s"]


def test_get(capsys, fixture_file):
    assert run(capsys, "--file", str(fixture_file), "get", "api", "x-health.port")[1] == "25902\n"
    assert run(capsys, "--file", str(fixture_file), "get", "shock", "desired")[1] == "stopped\n"
    assert run(capsys, "--file", str(fixture_file), "get", "store", "desired")[1] == "running\n"
    assert run(capsys, "--file", str(fixture_file), "get", "store", "x-health")[1] == \
        '{"url":"http://127.0.0.1:25901/ok","expect":200}\n'
    rc, _, err = run(capsys, "--file", str(fixture_file), "get", "store", "no.such.field")
    assert rc == 1 and "not found" in err
    assert run(capsys, "--file", str(fixture_file), "get", "ghost", "image")[0] == 1


def _edges(path: Path) -> list[tuple[str, str]]:
    """(before, after) pairs for START: depends_on and reversed x-stop-after."""
    doc = yaml.safe_load(path.read_text())
    edges = []
    for section in ("services", "x-host-services"):
        for name, e in (doc.get(section) or {}).items():
            deps = e.get("depends_on") or []
            for d in (deps.keys() if isinstance(deps, dict) else deps):
                edges.append((d, name))
            for later in e.get("x-stop-after") or []:
                edges.append((name, later))
    return edges


@pytest.mark.parametrize("which", ["fixture", "real"])
def test_order_respects_every_edge(capsys, fixture_file, which):
    path = fixture_file if which == "fixture" else REAL
    start = run(capsys, "--file", str(path), "order", "start")[1].split()
    stop = run(capsys, "--file", str(path), "order", "stop")[1].split()
    assert stop == list(reversed(start))
    assert len(start) == len(set(start))
    edges = _edges(path)
    assert edges, "the file has no ordering edges to check"
    for before, after in edges:
        assert start.index(before) < start.index(after), f"start: {before} must precede {after}"
        assert stop.index(after) < stop.index(before), f"stop: {after} must precede {before}"
    assert "far" not in start, "external entries are not started or stopped here"


def test_the_real_stop_order_is_workers_server_postgres_and_shock_then_mongo(capsys):
    stop = run(capsys, "--file", str(REAL), "order", "stop")[1].split()
    for w in ("gowe-workers-cpu", "gowe-workers-hackathon", "gowe-workers-dev", "gowe-worker-model-router"):
        assert stop.index(w) < stop.index("gowe-server")
    assert stop.index("gowe-server") < stop.index("gowe-postgres")
    assert stop.index("shock") < stop.index("shock-mongodb")


def test_a_cycle_is_an_order_error(capsys, tmp_path):
    doc = yaml.safe_load(FIXTURE)
    doc["services"]["store"]["depends_on"] = ["api"]
    p = tmp_path / "cycle.yaml"
    p.write_text(yaml.safe_dump(doc))
    rc, _, err = run(capsys, "--file", str(p), "order", "start")
    assert rc == 2 and "dependency cycle" in err and "api" in err and "store" in err


# --------------------------------------------------------------------------- #
# check, with faked probes
# --------------------------------------------------------------------------- #

def _probes(http=None, listeners=(), cmdlines=None, parents=None, gpus=None,
            uids=frozenset({1000})):
    http = http or {}
    return ct.Probes(
        http=lambda url, timeout: http.get(url),
        listeners=lambda: [ct.Listener(*entry) for entry in listeners],
        cmdlines=lambda: dict(cmdlines or {}),
        parents=lambda: dict(parents or {}),
        gpu_apps=lambda: gpus,
        ephemeral=lambda: (32768, 60999),
        watched_uids=lambda: set(uids),
    )


def _healthy(**over):
    """Everything in FIXTURE as it should be."""
    kw = {
        "http": {"http://127.0.0.1:25901/ok": 200, "http://127.0.0.1:9101/v1/models": 200,
                 "http://far.example:8100/healthz": 200},
        "listeners": [(25901, 1000, 11), (25902, 1000, 12), (25904, 1000, 14),
                       (25905, 1000, 15), (9101, 1000, 21)],
        "cmdlines": {31: "./bin/gowe-worker-prod --name a1 --group alpha",
                      32: "./bin/gowe-worker-prod --name a2 --group alpha",
                      33: "./bin/gowe-worker-prod --name a3 --group alpha",
                      41: "./bin/gowe-worker-prod --name cpu-worker-1",
                      42: "./bin/gowe-worker-prod --name cpu-multi-1"},
        "parents": {12: 1, 120: 12, 21: 1, 210: 21},
        "gpus": {120: {3}, 210: {3}},
    }
    kw.update(over)
    return _probes(**kw)


def _statuses(capsys, path, probes) -> tuple[int, dict[str, dict]]:
    rc, out, _ = run(capsys, "--file", str(path), "check", "--json", probes=probes)
    doc = json.loads(out)
    assert doc["ok"] == (rc == 0)
    return rc, {e["name"]: e for e in doc["entries"]}


def test_check_all_ok(capsys, fixture_file):
    rc, st = _statuses(capsys, fixture_file, _healthy())
    assert rc == 0, st
    assert st["store"]["status"] == "ok"
    assert st["api"]["status"] == "ok" and st["api"]["extra"]["gpus"] == [3]
    assert st["spare"]["status"] == "stopped (as desired)"
    assert st["sfr-9102"]["status"] == "stopped (as desired)"
    assert st["gowe-workers-alpha"]["status"] == "ok"
    assert st["far"]["status"] == "external ok"
    # x-fatal: false and down is reported, but does not fail the check
    assert st["optional"]["status"] == "ok"


def test_check_down_when_desired_running(capsys, fixture_file):
    probes = _healthy(http={"http://127.0.0.1:9101/v1/models": 200})   # store answers nothing
    rc, st = _statuses(capsys, fixture_file, probes)
    assert rc == 1
    assert st["store"]["status"] == "DOWN (desired running)"
    assert st["store"]["failed"] is True


def test_check_wrong_status_code_is_down(capsys, fixture_file):
    probes = _healthy(http={"http://127.0.0.1:25901/ok": 503, "http://127.0.0.1:9101/v1/models": 200})
    rc, st = _statuses(capsys, fixture_file, probes)
    assert rc == 1 and st["store"]["status"].startswith("DOWN")
    assert "503" in st["store"]["detail"] and "expected 200" in st["store"]["detail"]


def test_check_up_when_desired_stopped(capsys, fixture_file):
    probes = _healthy(listeners=[(25901, 1000, 11), (25902, 1000, 12), (25905, 1000, 15),
                                 (9101, 1000, 21), (25903, 1000, 13)])
    rc, st = _statuses(capsys, fixture_file, probes)
    assert rc == 1
    assert st["spare"]["status"] == "UP (desired stopped)"


def test_check_not_fatal_down_does_not_fail(capsys, fixture_file):
    probes = _healthy(listeners=[(25901, 1000, 11), (25902, 1000, 12), (25905, 1000, 15), (9101, 1000, 21)])
    rc, st = _statuses(capsys, fixture_file, probes)
    assert rc == 0, st
    assert st["optional"]["status"] == "down (desired running, x-fatal: false)"


def test_check_external_down_does_not_fail(capsys, fixture_file):
    probes = _healthy(http={"http://127.0.0.1:25901/ok": 200, "http://127.0.0.1:9101/v1/models": 200})
    rc, st = _statuses(capsys, fixture_file, probes)
    assert rc == 0
    assert st["far"]["status"] == "external down"


def test_check_worker_count_mismatch(capsys, fixture_file):
    cmd = {31: "./bin/gowe-worker-prod --name a1 --group alpha",
           41: "./bin/gowe-worker-prod --name cpu-worker-1",
           42: "./bin/gowe-worker-prod --name cpu-multi-1",
           # a process with the right words in another order of binaries is not a worker
           50: "bash -c grep --group alpha"}
    rc, st = _statuses(capsys, fixture_file, _healthy(cmdlines=cmd))
    assert rc == 1
    assert st["gowe-workers-alpha"]["status"] == "COUNT 1 (expected 3)"
    assert st["gowe-workers-beta"]["status"] == "ok"


def test_check_gpu_mismatch(capsys, fixture_file):
    rc, st = _statuses(capsys, fixture_file, _healthy(gpus={120: {5}, 210: {3}}))
    assert rc == 1
    assert "GPU MISMATCH (expected 3, saw [5])" in st["api"]["status"]
    assert st["sfr-9101"]["status"] == "ok"


def test_check_without_nvidia_smi_skips_the_gpu(capsys, fixture_file):
    rc, st = _statuses(capsys, fixture_file, _healthy(gpus=None))
    assert rc == 0
    assert "gpu not checked" in st["api"]["detail"]


def test_check_lists_undeclared_listeners(capsys, fixture_file):
    probes = _healthy(listeners=[
        (25901, 1000, 11), (25902, 1000, 12), (25905, 1000, 15), (9101, 1000, 21),
        (25999, 1000, 99),     # undeclared, ours            -> listed
        (25998, 2000, None),   # undeclared, someone else's  -> not listed
        (25990, 1000, 98),     # x-check ignore-ports        -> not listed
        (25955, 1000, 97),     # x-check ignore-port-ranges  -> not listed
        (40000, 1000, 96),     # ephemeral                   -> not listed
    ])
    rc, st = _statuses(capsys, fixture_file, probes)
    undeclared = sorted(n for n, e in st.items() if e["status"] == "undeclared")
    assert undeclared == [":25999"]
    assert rc == 0, "an undeclared listener is informational"


def test_check_text_output(capsys, fixture_file):
    rc, out, _ = run(capsys, "--file", str(fixture_file), "check", probes=_healthy())
    assert rc == 0
    assert out.splitlines()[-1] == "check: ok"
    assert any(line.startswith("store ") and " ok " in line for line in out.splitlines())


def test_the_real_file_checks_against_fake_probes_without_network(capsys):
    """Every probe is faked: nothing answers. The run must still complete and
    report every desired-running entry DOWN — proving no real probe ran."""
    rc, st = _statuses(capsys, REAL, _probes())
    assert rc == 1
    assert st["qdrant"]["status"] == "DOWN (desired running)"
    assert st["sfr-9003"]["status"] == "stopped (as desired)"
    assert st["model-router"]["status"] == "external down"


# --------------------------------------------------------------------------- #
# The reboot scripts read the file — and survive without it
# --------------------------------------------------------------------------- #

requires_shell = pytest.mark.skipif(
    not (shutil.which("bash") and shutil.which("jq") and shutil.which("timeout")),
    reason="needs bash, jq and timeout to run the scripts' own dry runs",
)


def _stubs(tmp_path: Path) -> dict[str, str]:
    """ss: nothing listens. apptainer: no instance exists. Plus a fake shockctl
    and stop-postgres.sh, which a dry run names but never executes."""
    stub = tmp_path / "stub-bin"
    stub.mkdir(exist_ok=True)
    (stub / "ss").write_text("#!/bin/sh\nexit 0\n")
    (stub / "apptainer").write_text('#!/bin/sh\necho "INSTANCE NAME    PID    IP    IMAGE"\n')
    marker = tmp_path / "EXECUTED"
    for name in ("ss", "apptainer"):
        (stub / name).chmod(0o755)
    fake = {}
    for name in ("shockctl", "stop-postgres.sh"):
        f = tmp_path / name
        f.write_text(f"#!/bin/sh\necho executed >> {marker}\n")
        f.chmod(0o755)
        fake[name] = str(f)
    reg = tmp_path / "registry.json"
    reg.write_text(json.dumps({"schema_version": 1, "display_order": [], "tenants": {}}))
    return {
        "PATH": f"{stub}:{os.environ.get('PATH', '')}",
        "RUN": str(tmp_path / "run"),
        "REGISTRY": str(reg),
        "STORES_ENV": str(tmp_path / "no-stores.env"),
        "SHOCKCTL": fake["shockctl"],
        "GOWE_PG_STOP": fake["stop-postgres.sh"],
        "COMPOSE_PYTHON": sys.executable,
    }


# restore.sh's gowe group fails (rc 1) on a host without GoWe's launcher.
GOWE_HOST = Path("/scout/wf/gowe/start-gowe.sh").exists()


def _script(tmp_path: Path, script: str, compose: Path | None, *args: str) -> tuple[int, str]:
    env = dict(os.environ, **_stubs(tmp_path))
    env.pop("COMPOSE_TOOL", None)
    env["COMPOSE_FILE"] = str(compose) if compose else str(tmp_path / "missing-compose.yaml")
    out = subprocess.run(["bash", str(OPS / script), "--dry-run", *args],
                         capture_output=True, text=True, env=env, timeout=300)
    assert not (tmp_path / "EXECUTED").exists(), "a dry run executed a launcher or stopper"
    # the dry run prints argv through `printf '%q '` with wide gaps; one space reads the same
    return out.returncode, re.sub(r" {2,}", " ", out.stdout + out.stderr)


@requires_shell
def test_restore_dry_run_takes_sfr_and_workers_from_the_file(tmp_path, fixture_file):
    rc, text = _script(tmp_path, "restore.sh", fixture_file, "--only", "sfr,gowe,shock")
    assert rc == 0 or not GOWE_HOST, text
    assert "--port 9101" in text and "CUDA_VISIBLE_DEVICES=3" in text, text
    assert "9102" not in text, f"a desired-stopped SFR port was planned:\n{text}"
    for port in range(9001, 9007):
        assert f"--port {port}" not in text, f"the built-in SFR list was used:\n{text}"
    assert "server :8091 + 5 workers" in text, text
    assert "would expect group alpha: 3 worker(s)" in text
    assert "would expect group default: 2 worker(s)" in text
    assert "not usable" not in text, text
    # shock is desired stopped in the fixture
    assert "compose.yaml says stopped — not started" in text


@requires_shell
def test_restore_dry_run_starts_shock_when_desired_running(tmp_path, fixture_file):
    doc = yaml.safe_load(FIXTURE)
    doc["x-host-services"]["shock"]["x-desired"] = "running"
    fixture_file.write_text(yaml.safe_dump(doc))
    rc, text = _script(tmp_path, "restore.sh", fixture_file, "--only", "shock")
    assert rc == 0, text
    assert f"[dry-run] {tmp_path / 'shockctl'} start" in text, text
    rc, text = _script(tmp_path, "restore.sh", fixture_file, "--skip", "preflight,stores,sidecars,sfr,apis,uis,gowe,labelers,proxy")
    assert "shockctl start" in text, "the shock group is not part of a default run"


@requires_shell
@pytest.mark.parametrize("broken", ["missing", "unparsable", "invalid"])
def test_restore_falls_back_to_built_in_values(tmp_path, broken):
    if broken == "missing":
        path = None
    else:
        path = tmp_path / "compose.yaml"
        if broken == "unparsable":
            path.write_text("services: [unclosed\n")
        else:
            doc = yaml.safe_load(FIXTURE)
            doc["services"]["store"].pop("image")          # fails validate
            path.write_text(yaml.safe_dump(doc))
    rc, text = _script(tmp_path, "restore.sh", path, "--only", "sfr,gowe,shock")
    assert rc == 0 or not GOWE_HOST, text
    assert "SFR ports: compose.yaml not usable" in text, text
    assert "GoWe worker counts: compose.yaml not usable" in text, text
    assert "using the built-in value" in text
    for port in range(9001, 9007):
        assert f"--port {port}" in text, text
    assert "CUDA_VISIBLE_DEVICES=5" in text
    assert "server :8091 + 18 workers" in text
    for spec in ("default: 11", "ragstack-hackathon: 4", "ragstack-dev: 2", "model-router: 1"):
        assert f"would expect group {spec} worker(s)" in text, text
    assert "shockctl start" in text, "Shock's built-in desired state is running"


@requires_shell
def test_pre_reboot_dry_run_order(tmp_path, fixture_file):
    rc, text = _script(tmp_path, "pre-reboot.sh", fixture_file)
    assert rc == 0, text
    marks = ["== 4. GoWe", "grace per group", "stop-postgres.sh", "== 5. sidecars", "== 6. SFR",
             "== 6b. Shock", "shockctl stop", "== 7. stores"]
    pos = []
    for m in marks:
        i = text.find(m, pos[-1] if pos else 0)
        assert i >= 0, f"{m!r} missing or out of order:\n{text}"
        pos.append(i)
    gowe = text[text.index("== 4. GoWe"):text.index("== 5. sidecars")]
    # The wait (or the note that there is nothing to wait for) names the file's grace periods.
    assert "alpha=45s" in gowe and "default=630s" in gowe, gowe
    assert "never SIGKILL" in gowe or "no gowe-worker to wait for" in gowe
    assert "kill -KILL" not in text and "kill -9" not in text
    sfr = text[text.index("== 6. SFR"):text.index("== 6b. Shock")]
    # exhaustive: the file's ports (9101 running, 9102 stopped) AND the built-ins
    for port in (9001, 9006, 9101, 9102):
        assert f":{port}]" in sfr, sfr


@requires_shell
def test_pre_reboot_falls_back_without_the_file(tmp_path):
    rc, text = _script(tmp_path, "pre-reboot.sh", None)
    assert rc == 0, text
    assert "GoWe worker grace periods (630s for every group): compose.yaml not usable" in text
    assert "SFR ports (:9001–:9006 only): compose.yaml not usable" in text
    sfr = text[text.index("== 6. SFR"):text.index("== 6b. Shock")]
    for port in range(9001, 9007):
        assert f":{port}]" in sfr, sfr
    assert "stop-postgres.sh" in text and "shockctl stop" in text


def test_no_pyyaml_anywhere_is_exit_3(tmp_path):
    """-S hides site-packages (and PyYAML with them); the re-exec flag stops the
    fallback interpreter from being tried, as if it had no PyYAML either."""
    env = dict(os.environ, COMPOSE_TOOL_REEXEC="1")
    out = subprocess.run([sys.executable, "-S", str(OPS / "compose_tool.py"), "--file", str(REAL), "validate"],
                         capture_output=True, text=True, env=env, timeout=60)
    assert out.returncode == 3, out.stdout + out.stderr
    assert "PyYAML is not importable" in out.stderr
