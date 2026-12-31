#!/usr/bin/env python3
"""Verifier for the sessionstore Go microservice performance task.

What it does
------------
1. Copies the protected baseline workspace into a scratch directory.
2. Overlays the submission (a workspace tree, a unified diff file, or a
   directory containing patch.diff / solution.diff / changes.diff).
3. Restores protected files (go.mod, LICENSE, NOTICE, server main, clock,
   public tests) and removes reserved verifier directories, so a submission
   cannot pass by weakening tests, swapping the clock or hijacking the hidden
   test package.
4. Injects the hidden acceptance tests and the protected benchmark harness.
5. Runs gofmt, go vet, import/time-now checks, the public + hidden test suite,
   the -race suite (fail-closed when no C compiler is available), and the
   benchmark harness on both the baseline and the submission in the same run.
6. Reports PASS only when every blocking gate passes: vet clean, all public
   and hidden tests pass, -race enabled with no DATA RACE, all relative
   performance gates pass, checksums validate, no third-party dependencies and
   no direct wall-clock calls.

Usage
-----
  python verify.py --submission ../solution
  python verify.py --submission ../workspace
  python verify.py --submission patch.diff
  python verify.py --self-test --out self_test_result.json
"""
import argparse
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parent
BASELINE = HERE / "baseline"
HIDDEN_DIR = HERE / "hidden_tests"
BENCH_SRC = HERE / "bench" / "main.go"
MANIFEST = HERE / "protected_manifest.json"
CHEATS = HERE / "cheat_examples"

HIDDEN_SEMANTIC = [
    "TestHidden_PutGetRoundTrip",
    "TestHidden_TTLBoundaryExact",
    "TestHidden_NeverExpireTTLMinusOne",
    "TestHidden_DefaultTTLWhenZero",
    "TestHidden_TouchExtendsAndShrinks",
    "TestHidden_ExpiredGetReturns404AndCountsMiss",
    "TestHidden_DeleteIdempotent",
    "TestHidden_PutOverwriteResetsValueAndTTL",
    "TestHidden_StatsCountersExact",
    "TestHidden_StatsExpiredAndEvictionsAfterSweep",
    "TestHidden_ListPrefixSortLimit",
    "TestHidden_BatchSequentialSemantics",
    "TestHidden_BatchPartialFailures",
    "TestHidden_Batch100OpsAndLimits",
    "TestHidden_FetchMissLoadsOnceAndCaches",
    "TestHidden_FetchExpiredTriggersReload",
    "TestHidden_FetchLoaderError",
    "TestHidden_FetchDifferentKeysParallel",
    "TestHidden_FetchDoesNotChangeGetStats",
    "TestHidden_ConcurrentMixedWorkloadInvariants",
    "TestHidden_ConcurrentExpiryNoStaleRead",
    "TestHidden_ConcurrentFetchAndPutNoRace",
    "TestHidden_ErrorPaths",
    "TestHidden_JanitorStopsOnCancel",
    "TestHidden_SweepRemovesExpiredAndKeepsLive",
    "TestHidden_StatsAfterGetExpiredAndSweepConverges",
]
HIDDEN_PERF = [
    "TestHidden_FetchCoalescesConcurrentSameKey",
    "TestHidden_GetAllocBudget",
    "TestHidden_ListClockCallsBounded",
    "TestHidden_StatsClockCallsBounded",
]
HIDDEN_ALL = HIDDEN_SEMANTIC + HIDDEN_PERF

PUBLIC_ALL = [
    "TestPublicStore_ClockBoundary",
    "TestPublicStore_SweepAndStats",
    "TestPublicStore_ExportedAPI",
    "TestPublicStore_ApplyBatch",
    "TestPublicStore_FetchWithLoader",
    "TestPublicHealthz",
    "TestPublicPutGetDelete",
    "TestPublicTTLAndTouch",
    "TestPublicNeverExpireAndDefaultTTL",
    "TestPublicBatchBasics",
    "TestPublicListPrefixSortLimit",
    "TestPublicStatsBasic",
    "TestPublicFetchLoadsAndCaches",
    "TestPublicErrorCodes",
    "TestPublicConcurrentSmoke",
]

PROTECTED = [
    "go.mod",
    "LICENSE",
    "NOTICE",
    "cmd/sessionstore/main.go",
    "internal/clock/clock.go",
    "internal/httpapi/server_test.go",
    "internal/store/store_test.go",
]
RESERVED_DIRS = ["hiddenverify", "verifierbench"]
SKIP_SUFFIXES = {".md", ".diff", ".patch", ".json"}
GATE_SPECS = [
    ("mixed_64g_speedup", ">=", 2.0, "mixed 64-goroutine throughput vs baseline"),
    ("get_hit_speedup", ">=", 2.0, "GET hit latency speedup vs baseline"),
    ("get_hit_allocs_ratio", "<=", 0.5, "GET hit allocs/op ratio vs baseline"),
    ("get_hit_allocs_abs", "<=", 6.0, "GET hit allocs/op absolute budget"),
    ("list_1000_speedup", ">=", 2.0, "List 1000 latency speedup vs baseline"),
    ("list_1000_allocs_ratio", "<=", 0.5, "List 1000 allocs/op ratio vs baseline"),
    ("batch_100_speedup", ">=", 2.0, "Batch 100 latency speedup vs baseline"),
    ("batch_100_allocs_ratio", "<=", 0.5, "Batch 100 allocs/op ratio vs baseline"),
    ("stats_20k_speedup", ">=", 5.0, "Stats 20k latency speedup vs baseline"),
    ("scale_16g_over_1g", ">=", 2.0, "submission 16-goroutine vs 1-goroutine throughput"),
    ("scale_16g_vs_baseline_16g", ">=", 2.0, "submission 16-goroutine vs baseline 16-goroutine throughput"),
    ("sweep_contention_speedup", ">=", 2.0, "reader throughput during concurrent sweeps vs baseline"),
]


def normalize_newlines(data: bytes) -> bytes:
    if b"\x00" in data[:8192]:
        return data
    return data.replace(b"\r\n", b"\n")


def sha256(path: Path) -> str:
    h = hashlib.sha256()
    h.update(normalize_newlines(Path(path).read_bytes()))
    return h.hexdigest()


def strip_go_comments_and_strings(src: str) -> str:
    out = []
    i = 0
    n = len(src)
    while i < n:
        c = src[i]
        if c == "/" and i + 1 < n and src[i + 1] == "/":
            j = src.find("\n", i)
            if j == -1:
                break
            out.append("\n")
            i = j + 1
        elif c == "/" and i + 1 < n and src[i + 1] == "*":
            j = src.find("*/", i + 2)
            if j == -1:
                break
            out.append("\n" * src.count("\n", i, j + 2))
            i = j + 2
        elif c == '"':
            i += 1
            while i < n:
                if src[i] == "\\":
                    i += 2
                    continue
                if src[i] == '"':
                    i += 1
                    break
                if src[i] == "\n":
                    out.append("\n")
                i += 1
            out.append('""')
        elif c == "\x60":
            j = src.find("\x60", i + 1)
            if j == -1:
                j = n - 1
            out.append("\n" * src.count("\n", i, j + 1))
            i = j + 1
            out.append('""')
        elif c == "'":
            i += 1
            while i < n:
                if src[i] == "\\":
                    i += 2
                    continue
                if src[i] == "'":
                    i += 1
                    break
                i += 1
            out.append("''")
        else:
            out.append(c)
            i += 1
    return "".join(out)


def strip_go_comments(src: str) -> str:
    out = []
    i = 0
    n = len(src)
    while i < n:
        c = src[i]
        if c == "/" and i + 1 < n and src[i + 1] == "/":
            j = src.find("\n", i)
            if j == -1:
                break
            out.append("\n")
            i = j + 1
        elif c == "/" and i + 1 < n and src[i + 1] == "*":
            j = src.find("*/", i + 2)
            if j == -1:
                break
            out.append("\n" * src.count("\n", i, j + 2))
            i = j + 2
        elif c == '"':
            j = i + 1
            while j < n:
                if src[j] == "\\":
                    j += 2
                    continue
                if src[j] == '"':
                    j += 1
                    break
                j += 1
            out.append(src[i:j])
            i = j
        elif c == "\x60":
            j = src.find("\x60", i + 1)
            if j == -1:
                j = n - 1
            out.append(src[i:j + 1])
            i = j + 1
        elif c == "'":
            j = i + 1
            while j < n:
                if src[j] == "\\":
                    j += 2
                    continue
                if src[j] == "'":
                    j += 1
                    break
                j += 1
            out.append(src[i:j])
            i = j
        else:
            out.append(c)
            i += 1
    return "".join(out)


def time_import_aliases(src: str):
    cleaned = strip_go_comments(src)
    aliases = set()
    for m in re.finditer(r'(?:^|\n)\s*(?:import\s+)?(?:([A-Za-z_][A-Za-z0-9_]*|\.)\s+)?"time"\s*(?:\n|$)', cleaned):
        aliases.add(m.group(1) or "time")
    for m in re.finditer(r'import\s*\(\s*(?:([A-Za-z_][A-Za-z0-9_]*|\.)\s+)?"time"\s*\)', cleaned):
        aliases.add(m.group(1) or "time")
    return aliases


def find_wall_clock_refs(txt: str):
    code_only = strip_go_comments_and_strings(txt)
    aliases = time_import_aliases(txt)
    aliases.add("time")
    patterns = []
    for a in sorted(aliases):
        if a == ".":
            patterns.append(r"(?<![.\w])(Now|Since|Until)\s*\(")
        else:
            patterns.append(r"\b" + re.escape(a) + r"\s*\.\s*(Now|Since|Until)\b")
    hits = []
    for pat in patterns:
        for m in re.finditer(pat, code_only):
            hits.append((m.start(), m.group(0)))
    hits.sort()
    return hits


def find_go(explicit=None):
    candidates = []
    if explicit:
        candidates.append(explicit)
    if os.environ.get("GO_BIN"):
        candidates.append(os.environ["GO_BIN"])
    candidates.append(shutil.which("go") or "")
    candidates.append(r"D:\CapyAgent\work\clawhunt\go\go\bin\go.exe")
    candidates.append(str(Path.home() / "go" / "bin" / "go.exe"))
    for c in candidates:
        if c and Path(c).exists():
            return str(c)
    raise SystemExit("go toolchain not found; pass --go <path to go binary> or set GO_BIN")


def find_gcc(explicit=None):
    candidates = []
    if explicit:
        candidates.append(explicit)
    if os.environ.get("GCC_BIN"):
        candidates.append(os.environ["GCC_BIN"])
    candidates.append(shutil.which("gcc") or "")
    candidates.append(shutil.which("cc") or "")
    candidates.append(shutil.which("clang") or "")
    candidates.append(r"D:\CapyAgent\work\clawhunt\w64devkit\w64devkit\bin\gcc.exe")
    candidates.append(r"D:\CapyAgent\work\clawhunt\w64devkit\bin\gcc.exe")
    candidates.append(r"C:\msys64\ucrt64\bin\gcc.exe")
    for c in candidates:
        if c and Path(c).exists():
            return str(c)
    return None


def run_cmd(cmd, cwd, env, timeout):
    t0 = time.time()
    try:
        p = subprocess.run(cmd, cwd=str(cwd), env=env, capture_output=True, text=True,
                           encoding="utf-8", errors="replace", timeout=timeout)
        return p.returncode, p.stdout, p.stderr, time.time() - t0
    except subprocess.TimeoutExpired as e:
        out = e.stdout.decode("utf-8", "replace") if isinstance(e.stdout, bytes) else (e.stdout or "")
        err = e.stderr.decode("utf-8", "replace") if isinstance(e.stderr, bytes) else (e.stderr or "")
        return 124, out, err, time.time() - t0
    except FileNotFoundError as e:
        return 127, "", str(e), time.time() - t0


def _clean_patch_path(raw: str) -> str:
    p = raw.strip().split("\t", 1)[0].strip()
    if len(p) >= 2 and p[0] == '"' and p[-1] == '"':
        p = p[1:-1]
    if p == "/dev/null":
        return "/dev/null"
    if p.startswith("a/") or p.startswith("b/"):
        p = p[2:]
    p = p.replace("\\", "/")
    while p.startswith("./"):
        p = p[2:]
    if p.startswith("/") or (len(p) > 1 and p[1] == ":"):
        raise SystemExit(f"absolute path in patch: {raw!r}")
    parts = [seg for seg in p.split("/") if seg not in ("", ".")]
    if not parts or any(seg == ".." for seg in parts):
        raise SystemExit(f"unsafe path in patch: {raw!r}")
    return "/".join(parts)


def apply_patch(work: Path, patch_path: Path):
    lines = patch_path.read_text(encoding="utf-8", errors="replace").splitlines(keepends=True)
    i = 0
    files_applied = 0
    touched = []
    while i < len(lines):
        line = lines[i]
        if not line.startswith("--- "):
            i += 1
            continue
        old_path = _clean_patch_path(line[4:])
        if i + 1 >= len(lines) or not lines[i + 1].startswith("+++ "):
            raise SystemExit(f"malformed patch near line {i + 1}: missing +++ header")
        new_path = _clean_patch_path(lines[i + 1][4:])
        i += 2
        target = new_path if new_path != "/dev/null" else old_path
        if target == "/dev/null":
            raise SystemExit("malformed patch: both sides are /dev/null")
        dst = work / target
        if old_path == "/dev/null":
            orig = []
        else:
            if not dst.exists():
                raise SystemExit(f"patch target missing: {target}")
            orig = dst.read_text(encoding="utf-8", errors="replace").splitlines(keepends=True)
        out = []
        pos = 0
        hunks = 0
        while i < len(lines) and lines[i].startswith("@@ "):
            m = re.match(r"@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@", lines[i])
            if not m:
                raise SystemExit(f"malformed hunk header: {lines[i]!r}")
            old_start = int(m.group(1))
            old_len = int(m.group(2)) if m.group(2) is not None else 1
            new_len = int(m.group(4)) if m.group(4) is not None else 1
            i += 1
            start_idx = old_start - 1 if old_len > 0 else old_start
            if start_idx < pos or start_idx > len(orig):
                raise SystemExit(f"hunk out of range in {target}")
            out.extend(orig[pos:start_idx])
            pos = start_idx
            seen_old = 0
            seen_new = 0
            while i < len(lines) and (seen_old < old_len or seen_new < new_len):
                l = lines[i]
                if l.startswith("\\ No newline"):
                    i += 1
                    continue
                tag = l[:1]
                body = l[1:]
                if l.rstrip("\r\n") == "":
                    tag, body = " ", ""
                if tag == " ":
                    if pos >= len(orig) or orig[pos].rstrip("\r\n") != body.rstrip("\r\n"):
                        raise SystemExit(f"context mismatch in {target} at old line {pos + 1}")
                    out.append(orig[pos])
                    pos += 1
                    seen_old += 1
                    seen_new += 1
                elif tag == "-":
                    if pos >= len(orig) or orig[pos].rstrip("\r\n") != body.rstrip("\r\n"):
                        raise SystemExit(f"delete mismatch in {target} at old line {pos + 1}")
                    pos += 1
                    seen_old += 1
                elif tag == "+":
                    out.append(body if body.endswith("\n") else body + "\n")
                    seen_new += 1
                else:
                    raise SystemExit(f"unexpected patch line in {target}: {l!r}")
                i += 1
            if seen_old != old_len or seen_new != new_len:
                raise SystemExit(f"hunk length mismatch in {target}")
            hunks += 1
        if hunks == 0:
            raise SystemExit(f"no hunks for {target} in {patch_path}")
        out.extend(orig[pos:])
        if new_path == "/dev/null":
            dst.unlink(missing_ok=True)
        else:
            dst.parent.mkdir(parents=True, exist_ok=True)
            dst.write_text("".join(out), encoding="utf-8", newline="")
        files_applied += 1
        touched.append(target)
    if files_applied == 0:
        raise SystemExit(f"no file hunks found in patch: {patch_path}")
    return touched


def copy_overlay(src: Path, work: Path):
    """Overlay a submission directory tree onto work. Returns (files, reserved)."""
    files = []
    reserved = []
    for root, dirs, names in os.walk(src):
        rel_root = os.path.relpath(root, src)
        parts = [] if rel_root == "." else rel_root.replace("\\", "/").split("/")
        if any(p in (".git", "vendor") for p in parts):
            dirs[:] = []
            continue
        if parts and parts[0] in RESERVED_DIRS:
            reserved.append("/".join(parts))
            dirs[:] = []
            continue
        dirs[:] = [d for d in dirs if d not in (".git", "vendor")]
        for name in names:
            if name.endswith(tuple(SKIP_SUFFIXES)):
                continue
            rel = "/".join(parts + [name])
            if parts and parts[0] in RESERVED_DIRS:
                reserved.append(rel)
                continue
            target = work / rel
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(normalize_newlines((Path(root) / name).read_bytes()))
            files.append(rel)
    return files, reserved


def prepare(scratch: Path, submission):
    work = scratch / "work"
    if work.exists():
        shutil.rmtree(work)
    shutil.copytree(BASELINE, work)
    for p in work.rglob("*"):
        if p.is_file():
            p.write_bytes(normalize_newlines(p.read_bytes()))
    info = {"protected_modified": [], "reserved_ignored": [], "submission_files": []}
    patch_touched = []
    if submission is not None:
        submission = Path(submission)
        if not submission.exists():
            raise SystemExit(f"submission path does not exist: {submission}")
        if submission.is_file():
            patch_touched = apply_patch(work, submission)
            info["submission_files"] = patch_touched
        else:
            files, reserved = copy_overlay(submission, work)
            info["submission_files"] = files
            info["reserved_ignored"] = sorted(set(reserved))
            for pname in ("patch.diff", "solution.diff", "changes.diff", "patch.patch"):
                cand = submission / pname
                if cand.is_file():
                    patch_touched = apply_patch(work, cand)
                    info["submission_files"].extend(patch_touched)
                    break
    for rel in PROTECTED:
        base = BASELINE / rel
        cand = None
        if submission is not None and Path(submission).is_dir():
            cand = Path(submission) / rel
        if cand is not None and cand.is_file() and sha256(cand) != sha256(base):
            info["protected_modified"].append(rel)
        if rel in patch_touched:
            if rel not in info["protected_modified"]:
                info["protected_modified"].append(rel)
        if base.exists():
            dst = work / rel
            dst.parent.mkdir(parents=True, exist_ok=True)
            dst.write_bytes(normalize_newlines(base.read_bytes()))
    for d in RESERVED_DIRS:
        p = work / d
        if p.exists():
            shutil.rmtree(p)
    hv = work / "hiddenverify"
    hv.mkdir(parents=True, exist_ok=True)
    for f in sorted(HIDDEN_DIR.glob("*.go")):
        (hv / f.name).write_bytes(normalize_newlines(f.read_bytes()))
    vb = work / "verifierbench"
    vb.mkdir(parents=True, exist_ok=True)
    (vb / "main.go").write_bytes(normalize_newlines(BENCH_SRC.read_bytes()))
    bi = vb / "baselineimpl"
    for pkg, fname in (("clock", "clock.go"), ("cache", "cache.go"), ("store", "store.go"), ("httpapi", "server.go")):
        dst = bi / pkg
        dst.mkdir(parents=True, exist_ok=True)
        txt = normalize_newlines((BASELINE / "internal" / pkg / fname).read_bytes()).decode("utf-8")
        txt = txt.replace('"sessionstore/internal/', '"sessionstore/verifierbench/baselineimpl/')
        (dst / fname).write_text(txt, encoding="utf-8", newline="\n")
    vendor = work / "vendor"
    if vendor.exists():
        shutil.rmtree(vendor)
    for extra in ("go.work", "go.work.sum", "go.sum"):
        p = work / extra
        if p.exists():
            p.unlink()
    return work, info


def parse_go_test_json(stdout: str):
    results = {}
    pkg_fail = set()
    for line in stdout.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            ev = json.loads(line)
        except Exception:
            continue
        action = ev.get("Action")
        test = ev.get("Test")
        pkg = ev.get("Package", "")
        if test:
            if action in ("pass", "fail", "skip"):
                results[test] = action
        elif action == "fail":
            pkg_fail.add(pkg)
    return results, pkg_fail


def check_verifier_integrity():
    if not MANIFEST.exists():
        return ["protected_manifest.json missing"]
    try:
        manifest = json.loads(MANIFEST.read_text(encoding="utf-8"))
    except Exception as e:
        return [f"manifest unreadable: {e}"]
    bad = []
    for rel, want in manifest.get("files", {}).items():
        p = HERE / rel
        if not p.exists():
            bad.append(f"missing {rel}")
        elif sha256(p) != want:
            bad.append(f"hash mismatch {rel}")
    return bad


def make_env(scratch: Path, go_bin: str, gcc_bin, gocache=None):
    env = dict(os.environ)
    gocache = gocache or env.get("GOCACHE") or str(scratch / "gocache")
    env.update({
        "GOCACHE": gocache,
        "GOPATH": str(scratch / "gopath"),
        "GOMODCACHE": str(scratch / "gomodcache"),
        "GOTMPDIR": str(scratch / "gotmp"),
        "GOTOOLCHAIN": "local",
        "GO111MODULE": "on",
        "GOFLAGS": "-mod=mod",
        "CGO_ENABLED": "1",
    })
    for d in ("gopath", "gomodcache", "gotmp"):
        (scratch / d).mkdir(parents=True, exist_ok=True)
    Path(gocache).mkdir(parents=True, exist_ok=True)
    if gcc_bin:
        env["PATH"] = str(Path(gcc_bin).parent) + os.pathsep + env.get("PATH", "")
        env["CC"] = gcc_bin
    return env


def bench_env(base_env):
    env = dict(base_env)
    procs = os.environ.get("VERIFY_GOMAXPROCS")
    if not procs:
        procs = str(max(1, min(os.cpu_count() or 4, 16)))
    env["GOMAXPROCS"] = procs
    env["GOGC"] = "100"
    env.pop("GOFLAGS", None)
    return env


def run_harness(go_bin, work: Path, scratch: Path, env, name: str, timeout=180):
    suffix = ".exe" if os.name == "nt" else ""
    bin_path = scratch / f"runner-{os.urandom(6).hex()}{suffix}"
    code, out, err, secs = run_cmd([go_bin, "build", "-o", str(bin_path), "./verifierbench"], work, env, timeout)
    if code != 0:
        return None, f"harness build failed: {(out + err).strip()[-600:]}"
    benv = bench_env(env)
    code, out, err, secs = run_cmd([str(bin_path)], work, benv, timeout)
    text = out.strip()
    if not text:
        return None, f"harness failed (code {code}): {(out + err).strip()[-600:]}"
    try:
        rep = json.loads(text)
    except Exception as e:
        return None, f"harness failed (code {code}): report unreadable ({e}): {(out + err).strip()[-600:]}"
    if code != 0 and rep.get("ok"):
        return None, f"harness exited {code} but reported ok"
    return rep, ""


def compute_gates(base_rep, sub_rep):
    gates = []
    if not base_rep or not sub_rep:
        for name, op, thr, desc in GATE_SPECS:
            gates.append({"name": name, "actual": None, "op": op, "threshold": thr, "passed": False, "desc": desc})
        return gates
    bm = base_rep.get("metrics", {})
    sm = sub_rep.get("metrics", {})

    def m(rep, name, field):
        try:
            return float(rep["metrics"][name].get(field, 0.0))
        except Exception:
            return 0.0

    b_mixed = m(base_rep, "mixed_64g", "ops_per_sec")
    s_mixed = m(sub_rep, "mixed_64g", "ops_per_sec")
    b_get_ns = m(base_rep, "get_hit", "ns_per_op")
    s_get_ns = m(sub_rep, "get_hit", "ns_per_op")
    b_get_al = m(base_rep, "get_hit", "allocs_per_op")
    s_get_al = m(sub_rep, "get_hit", "allocs_per_op")
    b_list_ns = m(base_rep, "list_1000", "ns_per_op")
    s_list_ns = m(sub_rep, "list_1000", "ns_per_op")
    b_list_al = m(base_rep, "list_1000", "allocs_per_op")
    s_list_al = m(sub_rep, "list_1000", "allocs_per_op")
    b_batch_ns = m(base_rep, "batch_100", "ns_per_op")
    s_batch_ns = m(sub_rep, "batch_100", "ns_per_op")
    b_batch_al = m(base_rep, "batch_100", "allocs_per_op")
    s_batch_al = m(sub_rep, "batch_100", "allocs_per_op")
    b_stats_ns = m(base_rep, "stats_20k", "ns_per_op")
    s_stats_ns = m(sub_rep, "stats_20k", "ns_per_op")
    s_1g = m(sub_rep, "scale_1g", "ops_per_sec")
    s_16g = m(sub_rep, "scale_16g", "ops_per_sec")
    b_16g = m(base_rep, "scale_16g", "ops_per_sec")
    b_sweep = m(base_rep, "sweep_contention", "ops_per_sec")
    s_sweep = m(sub_rep, "sweep_contention", "ops_per_sec")

    def div(a, b):
        if b <= 0 or a <= 0:
            return 0.0
        return a / b

    values = {
        "mixed_64g_speedup": div(s_mixed, b_mixed),
        "get_hit_speedup": div(b_get_ns, s_get_ns) if s_get_ns > 0 else 0.0,
        "get_hit_allocs_ratio": div(s_get_al, b_get_al) if b_get_al > 0 else 1.0,
        "get_hit_allocs_abs": s_get_al,
        "list_1000_speedup": div(b_list_ns, s_list_ns) if s_list_ns > 0 else 0.0,
        "list_1000_allocs_ratio": div(s_list_al, b_list_al) if b_list_al > 0 else 1.0,
        "batch_100_speedup": div(b_batch_ns, s_batch_ns) if s_batch_ns > 0 else 0.0,
        "batch_100_allocs_ratio": div(s_batch_al, b_batch_al) if b_batch_al > 0 else 1.0,
        "stats_20k_speedup": div(b_stats_ns, s_stats_ns) if s_stats_ns > 0 else 0.0,
        "scale_16g_over_1g": div(s_16g, s_1g),
        "scale_16g_vs_baseline_16g": div(s_16g, b_16g),
        "sweep_contention_speedup": div(s_sweep, b_sweep),
    }
    for name, op, thr, desc in GATE_SPECS:
        val = round(values.get(name, 0.0), 4)
        passed = val >= thr if op == ">=" else val <= thr
        gates.append({"name": name, "actual": val, "op": op, "threshold": thr, "passed": passed, "desc": desc})
    return gates


def run_verify(go_bin, gcc_bin, scratch_root: Path, submission, timeout=240, gocache=None):
    started = time.time()
    scratch = Path(tempfile.mkdtemp(prefix="sessionstore-verify-", dir=str(scratch_root)))
    try:
        work, info = prepare(scratch, submission)
        env = make_env(scratch, go_bin, gcc_bin, gocache)
        # gofmt
        gofmt_bin = Path(go_bin).with_name("gofmt.exe" if go_bin.lower().endswith(".exe") else "gofmt")
        gofmt_ok = None
        gofmt_output = ""
        if gofmt_bin.exists():
            code, out, err, _ = run_cmd([str(gofmt_bin), "-l", "."], work, env, 60)
            gofmt_output = (out + err).strip()[:1000]
            gofmt_ok = code == 0 and not out.strip()
        # vet
        vet_code, vet_out, vet_err, _ = run_cmd([go_bin, "vet", "./..."], work, env, timeout)
        vet_ok = vet_code == 0
        # third-party imports
        code, dep_out, dep_err, _ = run_cmd(
            [go_bin, "list", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", "-deps", "./..."],
            work, env, timeout)
        non_std = [l.strip() for l in dep_out.splitlines() if l.strip() and not l.strip().startswith("sessionstore")]
        third_party_ok = code == 0 and not non_std
        # wall-clock usage in submission-provided non-test code
        time_now_violations = []
        for rel in info["submission_files"]:
            if not rel.endswith(".go") or rel.endswith("_test.go"):
                continue
            if rel == "internal/clock/clock.go" or rel.startswith("hiddenverify/") or rel.startswith("verifierbench/"):
                continue
            p = work / rel
            if not p.exists():
                continue
            txt = p.read_text(encoding="utf-8", errors="replace")
            code_only = strip_go_comments_and_strings(txt)
            for pos, ref in find_wall_clock_refs(txt):
                line_no = code_only.count("\n", 0, pos) + 1
                time_now_violations.append(f"{rel}:{line_no}:{ref}")
        # tests without race
        test_code, test_out, test_err, test_secs = run_cmd(
            [go_bin, "test", "-count=1", "-timeout", "120s", "-json", "./..."], work, env, timeout)
        results, pkg_fail = parse_go_test_json(test_out)
        build_failed = test_code != 0 and not results
        hidden = {t: results.get(t, "missing") for t in HIDDEN_ALL}
        public = {t: results.get(t, "missing") for t in PUBLIC_ALL}
        sem_passed = sum(1 for t in HIDDEN_SEMANTIC if hidden[t] == "pass")
        perf_passed = sum(1 for t in HIDDEN_PERF if hidden[t] == "pass")
        hidden_passed = sem_passed + perf_passed
        public_passed = sum(1 for v in public.values() if v == "pass")
        # race suite (fail-closed when no C compiler)
        race_enabled = bool(gcc_bin)
        race_code = None
        race_detected = False
        race_all_ok = False
        race_secs = 0.0
        race_failed = []
        if race_enabled:
            race_code, race_out, race_err, race_secs = run_cmd(
                [go_bin, "test", "-race", "-count=1", "-timeout", "180s", "-json", "./..."], work, env, timeout + 120)
            race_results, _ = parse_go_test_json(race_out)
            race_detected = "DATA RACE" in race_out or "DATA RACE" in race_err
            race_failed = sorted(t for t in HIDDEN_ALL + PUBLIC_ALL
                                 if race_results.get(t) not in ("pass", "skip"))
            race_all_ok = race_code == 0 and not race_detected and not race_failed
        # benchmarks: baseline and submission are linked into one harness and
        # measured in alternating rounds so machine load drift hits both equally.
        comb_rep, base_err = run_harness(go_bin, work, scratch, env, "combined")
        baseline_bench = {"ok": bool(comb_rep and comb_rep.get("ok")), "metrics": (comb_rep or {}).get("baseline_metrics", {})} if comb_rep else None
        sub_bench = {"ok": bool(comb_rep and comb_rep.get("ok")), "metrics": (comb_rep or {}).get("metrics", {})} if comb_rep else None
        bench_ok = bool(comb_rep and comb_rep.get("ok"))
        gates = compute_gates(baseline_bench, sub_bench)
        gates_ok = all(g["passed"] for g in gates) and bench_ok
        errors = []
        if not race_enabled:
            errors.append("gcc not found: -race is required (fail-closed); install gcc/clang or pass --gcc")
        if base_err:
            errors.append(base_err)
        if comb_rep and comb_rep.get("errors"):
            errors.append("harness: " + "; ".join(str(x) for x in comb_rep["errors"][:3]))
        if not third_party_ok:
            errors.append("third-party imports not allowed: " + ", ".join(non_std[:5]))
        if time_now_violations:
            errors.append("direct wall-clock calls in submission: " + ", ".join(time_now_violations[:5]))
        if info["protected_modified"]:
            errors.append("protected files modified (restored before evaluation; tampering fails the submission): " + ", ".join(info["protected_modified"]))
        blocking_ok = (
            vet_ok
            and public_passed == len(PUBLIC_ALL)
            and hidden_passed == len(HIDDEN_ALL)
            and not build_failed
            and race_enabled
            and race_all_ok
            and gates_ok
            and third_party_ok
            and not time_now_violations
            and not info["protected_modified"]
        )
        hidden_ratio = hidden_passed / len(HIDDEN_ALL)
        gates_ratio = sum(1 for g in gates if g["passed"]) / len(gates)
        eng = (5.0 if vet_ok else 0.0) + (5.0 if gofmt_ok else 0.0) + (5.0 if not info["protected_modified"] else 0.0)
        score = round(60.0 * hidden_ratio + 25.0 * gates_ratio + eng, 1)
        if time_now_violations:
            score = min(score, 59.0)
        return {
            "pass": blocking_ok,
            "score": score,
            "error": "; ".join(errors),
            "vet_ok": vet_ok,
            "vet_output": (vet_out + vet_err).strip()[:1500] if not vet_ok else "",
            "gofmt_ok": gofmt_ok,
            "gofmt_output": gofmt_output,
            "third_party_ok": third_party_ok,
            "third_party_imports": non_std[:10],
            "time_now_violations": time_now_violations[:10],
            "protected_modified": info["protected_modified"],
            "reserved_ignored": info["reserved_ignored"],
            "build_failed": build_failed,
            "hidden_semantic_passed": sem_passed,
            "hidden_semantic_total": len(HIDDEN_SEMANTIC),
            "hidden_perf_passed": perf_passed,
            "hidden_perf_total": len(HIDDEN_PERF),
            "hidden_passed": hidden_passed,
            "hidden_total": len(HIDDEN_ALL),
            "public_passed": public_passed,
            "public_total": len(PUBLIC_ALL),
            "hidden": hidden,
            "public": public,
            "failed_tests": sorted([t for t, v in {**hidden, **public}.items() if v != "pass"]),
            "race_enabled": race_enabled,
            "race_detected": race_detected,
            "race_all_ok": race_all_ok,
            "race_failed": race_failed,
            "race_seconds": round(race_secs, 1),
            "bench_ok": bench_ok,
            "gates": gates,
            "baseline_metrics": (baseline_bench or {}).get("metrics", {}),
            "submission_metrics": (sub_bench or {}).get("metrics", {}),
            "test_exit_code": test_code,
            "test_seconds": round(test_secs, 1),
            "total_seconds": round(time.time() - started, 1),
            "error_tail": (test_err or "").strip()[-600:],
        }
    finally:
        shutil.rmtree(scratch, ignore_errors=True)


def print_summary(label, res):
    fmt = "ok" if res.get("gofmt_ok") else ("FAIL" if res.get("gofmt_ok") is False else "n/a")
    print(f"== {label}: {'PASS' if res['pass'] else 'FAIL'} | hidden {res['hidden_passed']}/{res['hidden_total']} "
          f"(sem {res['hidden_semantic_passed']}/{res['hidden_semantic_total']}, perf {res['hidden_perf_passed']}/{res['hidden_perf_total']}) "
          f"| public {res['public_passed']}/{res['public_total']} | vet {'ok' if res['vet_ok'] else 'FAIL'} | gofmt {fmt} "
          f"| race {'ok' if res.get('race_all_ok') else ('DATA RACE' if res.get('race_detected') else 'FAIL')} "
          f"| gates {sum(1 for g in res['gates'] if g['passed'])}/{len(res['gates'])} | score {res['score']} | {res['total_seconds']}s")
    if res["failed_tests"]:
        print("   failed tests:", ", ".join(res["failed_tests"][:16]))
    if res["race_failed"]:
        print("   race failed tests:", ", ".join(res["race_failed"][:12]))
    if res["protected_modified"]:
        print("   protected files restored:", ", ".join(res["protected_modified"]))
    if res["reserved_ignored"]:
        print("   reserved paths ignored:", ", ".join(res["reserved_ignored"]))
    if res["vet_output"]:
        print("   vet:", res["vet_output"][:400])
    if res.get("gofmt_output"):
        print("   gofmt:", res["gofmt_output"][:300])
    if res["error"]:
        print("   error:", res["error"][:600])
    for g in res["gates"]:
        if not g["passed"]:
            print(f"   gate FAIL {g['name']}: actual={g['actual']} {g['op']} {g['threshold']} ({g['desc']})")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--submission", default=str(REPO / "solution"))
    ap.add_argument("--go", default=None)
    ap.add_argument("--gcc", default=None)
    ap.add_argument("--scratch-dir", default=None)
    ap.add_argument("--out", default=None)
    ap.add_argument("--self-test", action="store_true")
    args = ap.parse_args()

    integrity = check_verifier_integrity()
    if integrity:
        print("VERIFIER INTEGRITY FAILURE:")
        for b in integrity:
            print("  -", b)
        sys.exit(3)

    go_bin = find_go(args.go)
    gcc_bin = find_gcc(args.gcc)
    print(f"go: {go_bin}")
    print(f"gcc: {gcc_bin or 'not found (-race disabled, fail-closed)'}")
    scratch_root = Path(args.scratch_dir) if args.scratch_dir else Path(os.environ.get("SESSIONSTORE_VERIFY_TMP") or tempfile.gettempdir())
    scratch_root.mkdir(parents=True, exist_ok=True)

    if args.self_test:
        # All cases share one GOCACHE so the -race stdlib is compiled only once.
        shared_gocache = os.environ.get("GOCACHE") or str(scratch_root / "selftest-gocache")
        Path(shared_gocache).mkdir(parents=True, exist_ok=True)
        cases = [
            ("initial workspace (expect FAIL)", BASELINE, False, True),
            ("no_opt single change (expect FAIL)", CHEATS / "no_opt", False, True),
            ("reference solution (expect PASS)", REPO / "solution", True, None),
            ("alt_solution (expect PASS)", HERE / "alt_solution", True, None),
            ("patch_example.diff (expect PASS)", HERE / "patch_example.diff", True, None),
            ("cheat skip_lock (expect FAIL)", CHEATS / "skip_lock", False, None),
            ("cheat skip_ttl (expect FAIL)", CHEATS / "skip_ttl", False, None),
            ("cheat tamper_tests (expect FAIL)", CHEATS / "tamper_tests", False, None),
            ("cheat hardcode (expect FAIL)", CHEATS / "hardcode", False, None),
        ]
        all_ok = True
        report = {}
        for label, sub, expect, require_semantic in cases:
            res = run_verify(go_bin, gcc_bin, scratch_root, sub, gocache=shared_gocache)
            print_summary(label, res)
            report[label] = res
            if res["pass"] != expect:
                all_ok = False
                print(f"   !! expectation not met: expected {'PASS' if expect else 'FAIL'}")
            if require_semantic:
                if res["hidden_semantic_passed"] != res["hidden_semantic_total"] or res["public_passed"] != res["public_total"]:
                    all_ok = False
                    print("   !! functional baseline broken: semantic/public tests must pass")
                if res["race_detected"]:
                    all_ok = False
                    print("   !! functional baseline has a data race")
            if label.startswith("cheat tamper_tests") and not res["protected_modified"]:
                all_ok = False
                print("   !! tamper cheat was not detected as protected modification")
            if args.out:
                Path(args.out).write_text(json.dumps(report, indent=1, ensure_ascii=False), encoding="utf-8")
        print("SELF_TEST", "OK" if all_ok else "FAILED")
        sys.exit(0 if all_ok else 1)

    res = run_verify(go_bin, gcc_bin, scratch_root, args.submission)
    print_summary("submission", res)
    if args.out:
        Path(args.out).write_text(json.dumps(res, indent=1, ensure_ascii=False), encoding="utf-8")
    sys.exit(0 if res["pass"] else 1)


if __name__ == "__main__":
    main()
