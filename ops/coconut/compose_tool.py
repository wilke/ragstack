#!/usr/bin/env python3
"""compose_tool.py — read ops/coconut/compose.yaml for shell scripts and people.

    compose_tool.py [--file PATH] validate
    compose_tool.py [--file PATH] list [--section services|host|external|all]
                                       [--desired running|stopped|external]
                                       [--match GLOB] [--field F]...
    compose_tool.py [--file PATH] get NAME DOTTED.FIELD
    compose_tool.py [--file PATH] order start|stop
    compose_tool.py [--file PATH] check [--json]

compose.yaml is a DESCRIPTION of coconut's services (see its header); nothing
executes it. This tool is how restore.sh and pre-reboot.sh read facts from it,
and `check` compares it with the live host. Every subcommand is READ-ONLY: the
only network calls are GETs to the x-health URLs the file declares, and the
only host commands are `ss -ltnpeH` and `nvidia-smi --query-*`.

`list` prints one line per entry, fields separated by one space, `-` for a
missing value. Besides dotted paths into the entry, `--field` knows the
pseudo-fields name, section, desired, port (the first `expose` port) and ports
(all of them, comma-joined).

Exit codes: 0 ok; 1 validate problems, a `get` that found nothing, or a `check`
that found a difference; 2 usage or parse error; 3 PyYAML is not importable.

stdlib only, plus PyYAML. When PyYAML is missing from the interpreter that runs
this, it re-executes itself once with /rag/envs/ragstack/bin/python.
"""
from __future__ import annotations

import argparse
import fnmatch
import json
import os
import pwd
import re
import subprocess
import sys
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Iterable

FALLBACK_PYTHON = "/rag/envs/ragstack/bin/python"
_REEXEC_FLAG = "COMPOSE_TOOL_REEXEC"


def _import_yaml() -> Any:
    try:
        import yaml  # type: ignore[import-untyped]
        return yaml
    except ImportError:
        pass
    if not os.environ.get(_REEXEC_FLAG) and os.access(FALLBACK_PYTHON, os.X_OK) \
            and os.path.realpath(sys.executable) != os.path.realpath(FALLBACK_PYTHON):
        os.environ[_REEXEC_FLAG] = "1"
        os.execv(FALLBACK_PYTHON, [FALLBACK_PYTHON, os.path.abspath(__file__), *sys.argv[1:]])
    print(f"compose_tool: PyYAML is not importable by {sys.executable}"
          f" nor by {FALLBACK_PYTHON}; cannot read compose.yaml", file=sys.stderr)
    sys.exit(3)


SECTIONS = {"services": "services", "host": "x-host-services", "external": "x-external-services"}
DESIRED = ("running", "stopped", "external")


class ComposeError(Exception):
    """The file cannot be read or has the wrong top-level shape (exit 2)."""


@dataclass
class Entry:
    name: str
    section: str          # services | host | external
    data: dict[str, Any]

    @property
    def desired(self) -> str:
        default = "external" if self.section == "external" else "running"
        return str(self.data.get("x-desired", default))

    @property
    def ports(self) -> list[int]:
        out = []
        for p in self.data.get("expose") or []:
            try:
                out.append(int(str(p).split("/")[0]))
            except ValueError:
                pass
        return out

    @property
    def fatal(self) -> bool:
        return self.data.get("x-fatal", True) is not False


@dataclass
class Compose:
    entries: list[Entry]
    raw: dict[str, Any]

    def get(self, name: str) -> Entry | None:
        return next((e for e in self.entries if e.name == name), None)


def load(path: Path) -> Compose:
    yaml = _import_yaml()
    try:
        raw = yaml.safe_load(path.read_text())
    except OSError as exc:
        raise ComposeError(f"cannot read {path}: {exc.strerror}") from exc
    except yaml.YAMLError as exc:
        raise ComposeError(f"{path} is not valid YAML: {exc}") from exc
    if not isinstance(raw, dict):
        raise ComposeError(f"{path}: top level is not a mapping")
    entries: list[Entry] = []
    for short, key in SECTIONS.items():
        block = raw.get(key) or {}
        if not isinstance(block, dict):
            raise ComposeError(f"{path}: `{key}` is not a mapping")
        for name, data in block.items():
            if not isinstance(data, dict):
                raise ComposeError(f"{path}: {key}.{name} is not a mapping")
            entries.append(Entry(str(name), short, data))
    if not any(e.section == "services" for e in entries):
        raise ComposeError(f"{path}: no `services:`")
    return Compose(entries, raw)


# ------------------------------------------------------------------ helpers

def lookup(entry: Entry, dotted: str) -> Any:
    pseudo = {"name": entry.name, "section": entry.section,
              "desired": entry.desired, "x-desired": entry.desired,
              "port": entry.ports[0] if entry.ports else None,
              "ports": ",".join(map(str, entry.ports)) or None}
    if dotted in pseudo:
        return pseudo[dotted]
    cur: Any = entry.data
    for part in dotted.split("."):
        if isinstance(cur, dict) and part in cur:
            cur = cur[part]
        elif isinstance(cur, list) and part.isdigit() and int(part) < len(cur):
            cur = cur[int(part)]
        else:
            return None
    return cur


def fmt(value: Any) -> str:
    if value is None:
        return "-"
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, (dict, list)):
        return json.dumps(value, separators=(",", ":"))
    return str(value)


def deps_of(entry: Entry) -> list[str]:
    dep = entry.data.get("depends_on") or []
    return list(dep.keys()) if isinstance(dep, dict) else [str(d) for d in dep]


def stop_after_of(entry: Entry) -> list[str]:
    return [str(x) for x in entry.data.get("x-stop-after") or []]


def parse_duration(text: Any) -> int | None:
    """compose durations: 630s, 2m, 1m30s, 1h → seconds; None if malformed."""
    if isinstance(text, int):
        return text
    m = re.fullmatch(r"(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?", str(text).strip())
    if not m or not any(m.groups()):
        return None
    h, mi, s = (int(g or 0) for g in m.groups())
    return h * 3600 + mi * 60 + s


# ----------------------------------------------------------------- validate

def health_problems(name: str, h: Any) -> list[str]:
    if not isinstance(h, dict):
        return [f"{name}: x-health is not a mapping"]
    kinds = [k for k in ("url", "port", "process") if k in h]
    if len(kinds) != 1:
        return [f"{name}: x-health needs exactly one of url/port/process (has {kinds or 'none'})"]
    unknown = set(h) - {"url", "port", "process", "expect", "timeout"}
    out = [f"{name}: x-health has unknown key(s) {sorted(unknown)}"] if unknown else []
    kind = kinds[0]
    if kind == "url" and not (isinstance(h["url"], str) and re.match(r"https?://", h["url"])):
        out.append(f"{name}: x-health.url is not an http(s) URL")
    if kind == "port" and not (isinstance(h["port"], int) and 0 < h["port"] < 65536):
        out.append(f"{name}: x-health.port is not a port number")
    if kind == "process":
        p = h["process"]
        if not (isinstance(p, str) and p) and not (
                isinstance(p, list) and p and all(isinstance(x, str) and x for x in p)):
            out.append(f"{name}: x-health.process is not a non-empty string or list of strings")
    if "expect" in h and (kind != "url" or not isinstance(h["expect"], int)):
        out.append(f"{name}: x-health.expect is only for url probes and must be an integer")
    if "timeout" in h and not isinstance(h["timeout"], (int, float)):
        out.append(f"{name}: x-health.timeout is not a number")
    return out


def validate(c: Compose) -> list[str]:
    problems: list[str] = []
    names = [e.name for e in c.entries]
    for n in sorted({n for n in names if names.count(n) > 1}):
        problems.append(f"{n}: defined in more than one section")
    known = set(names)
    for e in c.entries:
        if e.section == "services" and not e.data.get("image"):
            problems.append(f"{e.name}: services entry has no image")
        if e.desired not in DESIRED:
            problems.append(f"{e.name}: x-desired {e.desired!r} is not one of {', '.join(DESIRED)}")
        elif (e.desired == "external") != (e.section == "external"):
            problems.append(f"{e.name}: x-desired external is for x-external-services only (and required there)")
        if "x-health" in e.data:
            problems.extend(health_problems(e.name, e.data["x-health"]))
        if "x-gpu" in e.data:
            gpu = e.data["x-gpu"]
            if not isinstance(gpu, int) or isinstance(gpu, bool) or gpu < 0:
                problems.append(f"{e.name}: x-gpu is not a GPU index")
            else:
                cvd = (e.data.get("environment") or {}).get("CUDA_VISIBLE_DEVICES")
                if cvd is not None and str(cvd) != str(gpu):
                    problems.append(f"{e.name}: x-gpu {gpu} disagrees with CUDA_VISIBLE_DEVICES {cvd}")
        if "x-workers" in e.data:
            w = e.data["x-workers"]
            if not (isinstance(w, dict) and isinstance(w.get("count"), int) and w["count"] >= 0
                    and isinstance(w.get("group"), str) and w["group"]):
                problems.append(f"{e.name}: x-workers must be {{count: N, group: NAME}}")
        if "stop_grace_period" in e.data and parse_duration(e.data["stop_grace_period"]) is None:
            problems.append(f"{e.name}: stop_grace_period {e.data['stop_grace_period']!r} is not a duration")
        for dep in deps_of(e):
            if dep not in known:
                problems.append(f"{e.name}: depends_on {dep!r} is not an entry")
        for dep in stop_after_of(e):
            if dep not in known:
                problems.append(f"{e.name}: x-stop-after {dep!r} is not an entry")
    seen: dict[int, str] = {}
    for e in c.entries:
        if e.desired != "running":
            continue
        for p in e.ports:
            if p in seen:
                problems.append(f"port {p}: declared by both {seen[p]} and {e.name}")
            seen.setdefault(p, e.name)
    try:
        start_order(c)
    except ComposeError as exc:
        problems.append(str(exc))
    return problems


# -------------------------------------------------------------------- order

def start_order(c: Compose) -> list[str]:
    """Topological start order over services + host entries.

    Edge X → Y means "X starts before Y": Y depends_on X, or X x-stop-after Y
    (X outlives Y, so it must already be there when Y starts). Ties keep the
    file's order. The stop order is the reverse, which honours both kinds.
    """
    nodes = [e.name for e in c.entries if e.section != "external"]
    index = {n: i for i, n in enumerate(nodes)}
    after: dict[str, set[str]] = {n: set() for n in nodes}   # n → nodes that must start before n
    for e in c.entries:
        if e.name not in index:
            continue
        for dep in deps_of(e):
            if dep in index:
                after[e.name].add(dep)
        for later in stop_after_of(e):
            if later in index:
                after[later].add(e.name)
    order: list[str] = []
    done: set[str] = set()
    while len(order) < len(nodes):
        ready = [n for n in nodes if n not in done and after[n] <= done]
        if not ready:
            stuck = sorted((n for n in nodes if n not in done), key=index.__getitem__)
            raise ComposeError("dependency cycle among: " + ", ".join(stuck))
        n = min(ready, key=index.__getitem__)
        order.append(n)
        done.add(n)
    return order


# -------------------------------------------------------------------- check

@dataclass
class Listener:
    port: int
    uid: int | None
    pid: int | None


@dataclass
class Probes:
    """Everything `check` asks the host. Tests replace these."""
    http: Callable[[str, float], int | None]               # status code, None when unreachable
    listeners: Callable[[], list[Listener]]
    cmdlines: Callable[[], dict[int, str]]                  # pid → cmdline (space-joined)
    parents: Callable[[], dict[int, int]]                   # pid → ppid
    gpu_apps: Callable[[], dict[int, set[int]] | None]      # pid → GPU indices; None = no nvidia-smi
    ephemeral: Callable[[], tuple[int, int]]
    watched_uids: Callable[[], set[int]]


def _http(url: str, timeout: float) -> int | None:
    try:
        with urllib.request.urlopen(urllib.request.Request(url, method="GET"), timeout=timeout) as r:
            return int(r.status)
    except urllib.error.HTTPError as exc:
        return int(exc.code)
    except (urllib.error.URLError, OSError, ValueError):
        return None


def _listeners() -> list[Listener]:
    try:
        out = subprocess.run(["ss", "-ltnpeH"], capture_output=True, text=True, timeout=10).stdout
    except (OSError, subprocess.SubprocessError):
        return []
    result = []
    for line in out.splitlines():
        cols = line.split()
        if len(cols) < 4:
            continue
        m = re.search(r":(\d+)$", cols[3])
        if not m:
            continue
        uid = re.search(r"\buid:(\d+)", line)
        pid = re.search(r"pid=(\d+)", line)
        result.append(Listener(int(m.group(1)), int(uid.group(1)) if uid else None,
                               int(pid.group(1)) if pid else None))
    return result


def _proc_pids() -> Iterable[int]:
    for d in os.listdir("/proc"):
        if d.isdigit():
            yield int(d)


def _cmdlines() -> dict[int, str]:
    out = {}
    for pid in _proc_pids():
        try:
            raw = Path(f"/proc/{pid}/cmdline").read_bytes()
        except OSError:
            continue
        if raw:
            out[pid] = raw.replace(b"\0", b" ").decode(errors="replace").strip()
    return out


def _parents() -> dict[int, int]:
    out = {}
    for pid in _proc_pids():
        try:
            stat = Path(f"/proc/{pid}/stat").read_text()
        except OSError:
            continue
        out[pid] = int(stat.rsplit(")", 1)[1].split()[1])
    return out


def _gpu_apps() -> dict[int, set[int]] | None:
    try:
        gpus = subprocess.run(["nvidia-smi", "--query-gpu=index,uuid", "--format=csv,noheader"],
                              capture_output=True, text=True, timeout=20)
        apps = subprocess.run(["nvidia-smi", "--query-compute-apps=pid,gpu_uuid",
                               "--format=csv,noheader"], capture_output=True, text=True, timeout=20)
    except (OSError, subprocess.SubprocessError):
        return None
    if gpus.returncode or apps.returncode:
        return None
    by_uuid = {}
    for line in gpus.stdout.splitlines():
        idx, _, uuid = line.partition(",")
        by_uuid[uuid.strip()] = int(idx)
    out: dict[int, set[int]] = {}
    for line in apps.stdout.splitlines():
        pid, _, uuid = line.partition(",")
        if pid.strip().isdigit() and uuid.strip() in by_uuid:
            out.setdefault(int(pid), set()).add(by_uuid[uuid.strip()])
    return out


def _ephemeral() -> tuple[int, int]:
    try:
        lo, hi = Path("/proc/sys/net/ipv4/ip_local_port_range").read_text().split()
        return int(lo), int(hi)
    except (OSError, ValueError):
        return 32768, 60999


def _watched_uids() -> set[int]:
    uids = {os.getuid()}
    try:
        uids.add(pwd.getpwnam("svcbvbrc").pw_uid)
    except KeyError:
        pass
    return uids


def host_probes() -> Probes:
    return Probes(_http, _listeners, _cmdlines, _parents, _gpu_apps, _ephemeral, _watched_uids)


@dataclass
class Result:
    name: str
    section: str
    desired: str
    status: str
    detail: str = ""
    failed: bool = False
    extra: dict[str, Any] = field(default_factory=dict)


def _descendants(root: int, parents: dict[int, int]) -> set[int]:
    children: dict[int, list[int]] = {}
    for pid, ppid in parents.items():
        children.setdefault(ppid, []).append(pid)
    seen, todo = {root}, [root]
    while todo:
        for ch in children.get(todo.pop(), []):
            if ch not in seen:
                seen.add(ch)
                todo.append(ch)
    return seen


def check(c: Compose, probes: Probes) -> list[Result]:
    listeners = probes.listeners()
    listening = {l.port for l in listeners}
    pid_of = {l.port: l.pid for l in listeners if l.pid}
    cmdlines: dict[int, str] | None = None
    gpu_apps: dict[int, set[int]] | None = None
    gpu_loaded = False
    results: list[Result] = []

    for e in c.entries:
        h = e.data.get("x-health")
        r = Result(e.name, e.section, e.desired, "")
        if not isinstance(h, dict):
            r.status, r.detail = "no probe", "no x-health declared"
            results.append(r)
            continue
        expected_count = (e.data.get("x-workers") or {}).get("count")
        up, detail = False, ""
        if "url" in h:
            code = probes.http(h["url"], float(h.get("timeout", 5)))
            want = int(h.get("expect", 200))
            up = code == want
            detail = f"GET {h['url']} -> {code if code is not None else 'no answer'}"
            if code is not None and not up:
                detail += f" (expected {want})"
        elif "port" in h:
            up = int(h["port"]) in listening
            detail = f"tcp :{h['port']} {'listening' if up else 'not listening'}"
        else:
            if cmdlines is None:
                cmdlines = probes.cmdlines()
            needles = h["process"] if isinstance(h["process"], list) else [h["process"]]
            me = os.getpid()
            hits = [pid for pid, cmd in cmdlines.items()
                    if pid != me and all(n in cmd + " " for n in needles)]
            up = bool(hits)
            detail = f"{len(hits)} process(es) matching {needles}"
            if isinstance(expected_count, int):
                detail += f", expected {expected_count}"
                r.extra["count"] = len(hits)

        if e.desired == "external":
            r.status = "external ok" if up else "external down"
        elif e.desired == "stopped":
            r.status, r.failed = ("UP (desired stopped)", True) if up else ("stopped (as desired)", False)
        elif not up:
            if e.fatal:
                r.status, r.failed = "DOWN (desired running)", True
            else:
                r.status = "down (desired running, x-fatal: false)"
        elif isinstance(expected_count, int) and r.extra.get("count") != expected_count:
            r.status, r.failed = f"COUNT {r.extra.get('count')} (expected {expected_count})", True
        else:
            r.status = "ok"

        # GPU placement, for a running entry that names one and has a port owner.
        gpu = e.data.get("x-gpu")
        if isinstance(gpu, int) and up and e.desired == "running":
            if not gpu_loaded:
                gpu_apps, gpu_loaded = probes.gpu_apps(), True
            port = h.get("port") or (e.ports[0] if e.ports else None)
            owner = pid_of.get(int(port)) if port else None
            if gpu_apps is None:
                detail += "; gpu not checked (nvidia-smi unavailable)"
            elif owner is None:
                detail += "; gpu not checked (port owner not visible)"
            else:
                tree = _descendants(owner, probes.parents())
                seen = sorted(set().union(*(gpu_apps.get(p, set()) for p in tree)))
                r.extra["gpus"] = seen
                if seen != [gpu]:
                    r.status += f", GPU MISMATCH (expected {gpu}, saw {seen or 'none'})"
                    r.failed = True
                else:
                    detail += f"; gpu {gpu}"
        r.detail = detail
        results.append(r)

    # Listeners nobody declared, owned by this account or svcbvbrc.
    declared: set[int] = set()
    for e in c.entries:
        declared.update(e.ports)
        h = e.data.get("x-health")
        if isinstance(h, dict) and isinstance(h.get("port"), int):
            declared.add(h["port"])
    cfg = c.raw.get("x-check") or {}
    ignore = {int(p) for p in cfg.get("ignore-ports") or []}
    ranges = []
    for spec in cfg.get("ignore-port-ranges") or []:
        lo, _, hi = str(spec).partition("-")
        ranges.append((int(lo), int(hi or lo)))
    lo, hi = probes.ephemeral()
    ranges.append((lo, hi))
    uids = probes.watched_uids()
    for port in sorted({l.port for l in listeners if l.uid in uids}):
        if port in declared or port in ignore or any(a <= port <= b for a, b in ranges):
            continue
        pid = pid_of.get(port)
        results.append(Result(f":{port}", "-", "-", "undeclared",
                              f"pid {pid}" if pid else "owner pid not visible"))
    return results


# ---------------------------------------------------------------------- cli

def main(argv: list[str] | None = None, probes: Probes | None = None) -> int:
    ap = argparse.ArgumentParser(prog="compose_tool.py", description=__doc__.split("\n\n")[0])
    ap.add_argument("--file", default=os.environ.get("COMPOSE_FILE")
                    or str(Path(__file__).resolve().with_name("compose.yaml")))
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("validate")
    ls = sub.add_parser("list")
    ls.add_argument("--section", choices=["services", "host", "external", "all"], default="all")
    ls.add_argument("--desired", choices=DESIRED)
    ls.add_argument("--match", default="*", help="shell glob on the entry name")
    ls.add_argument("--field", action="append", default=[])
    gt = sub.add_parser("get")
    gt.add_argument("name")
    gt.add_argument("field")
    od = sub.add_parser("order")
    od.add_argument("direction", choices=["start", "stop"])
    ck = sub.add_parser("check")
    ck.add_argument("--json", action="store_true")
    try:
        args = ap.parse_args(argv)
    except SystemExit as exc:
        return 0 if exc.code == 0 else 2

    try:
        c = load(Path(args.file))
    except ComposeError as exc:
        print(f"compose_tool: {exc}", file=sys.stderr)
        return 2

    if args.cmd == "validate":
        problems = validate(c)
        for p in problems:
            print(p)
        if not problems:
            print(f"{args.file}: ok ({len(c.entries)} entries)")
        return 1 if problems else 0

    if args.cmd == "list":
        fields = [f for spec in (args.field or ["name"]) for f in spec.split(",") if f]
        for e in c.entries:
            if args.section != "all" and e.section != args.section:
                continue
            if args.desired and e.desired != args.desired:
                continue
            if not fnmatch.fnmatchcase(e.name, args.match):
                continue
            print(" ".join(fmt(lookup(e, f)) for f in fields))
        return 0

    if args.cmd == "get":
        e = c.get(args.name)
        value = lookup(e, args.field) if e else None
        if value is None:
            print(f"compose_tool: {args.name}.{args.field} not found", file=sys.stderr)
            return 1
        print(fmt(value))
        return 0

    if args.cmd == "order":
        try:
            order = start_order(c)
        except ComposeError as exc:
            print(f"compose_tool: {exc}", file=sys.stderr)
            return 2
        print("\n".join(order if args.direction == "start" else reversed(order)))
        return 0

    results = check(c, probes or host_probes())
    failed = any(r.failed for r in results)
    if args.json:
        print(json.dumps({"ok": not failed, "entries": [r.__dict__ for r in results]}, indent=2))
    else:
        width = max(len(r.name) for r in results)
        for r in results:
            print(f"{r.name:<{width}}  {r.status:<40}  {r.detail}")
        print("check: " + ("FAILED — see the upper-case statuses above" if failed else "ok"))
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
