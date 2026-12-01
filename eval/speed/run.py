#!/usr/bin/env python3
"""End-to-end speed benchmark for the wombat CLI.

Runs `wombat run` on eval task fixtures the way a user would (fresh process,
default settings, real tools, checkpoints and startup) and records, per run:
pass/fail, wall time including startup, model time, tool time, tokens
(including any worker sessions), cache reads, tool calls and delegations.

Usage:
  python3 eval/speed/run.py --wombat ./wombat --provider copilot \\
      --model claude-sonnet-5.5 --repeats 2 --jobs 3 --out base.json
  python3 eval/speed/run.py --compare base.json new.json

Each run gets its own temporary WOMBAT_HOME and workspace. Test files are
compared before and after the run; a run that edits them fails.
"""

import argparse
import concurrent.futures as cf
import datetime as dt
import glob
import hashlib
import json
import os
import shutil
import statistics
import subprocess
import sys
import tempfile
import time

TEST_SUFFIXES = ("_test.go", "_test.py", ".test.js", ".test.ts")


def load_tasks(tasks_dir, only):
    tasks = []
    for path in sorted(glob.glob(os.path.join(tasks_dir, "*.json"))):
        with open(path) as f:
            task = json.load(f)
        if only and not any(o in task["id"] for o in only):
            continue
        task["_dir"] = os.path.dirname(path)
        tasks.append(task)
    return tasks


def sh(cmd, cwd, timeout, env=None):
    p = subprocess.run(["sh", "-c", cmd], cwd=cwd, capture_output=True,
                       text=True, errors="replace", timeout=timeout, env=env)
    return p.returncode, p.stdout + p.stderr


def test_digest(root):
    h = hashlib.sha256()
    for dirpath, dirs, files in os.walk(root):
        dirs[:] = sorted(d for d in dirs if d != ".git")
        for name in sorted(files):
            if name.endswith(TEST_SUFFIXES):
                path = os.path.join(dirpath, name)
                h.update(os.path.relpath(path, root).encode())
                with open(path, "rb") as f:
                    h.update(f.read())
    return h.hexdigest()


def parse_time(s):
    return dt.datetime.fromisoformat(s.replace("Z", "+00:00"))


def session_stats(home):
    """Sum usage and timing over every session event log under home."""
    st = dict(steps=0, input=0, cached=0, output=0, model_s=0.0, tool_s=0.0,
              tool_calls=0, delegations=0, sessions=0)
    for path in glob.glob(os.path.join(home, "**", "*.events.jsonl"), recursive=True):
        st["sessions"] += 1
        started = None
        with open(path) as f:
            for line in f:
                try:
                    e = json.loads(line)
                except ValueError:
                    continue
                kind, fields = e.get("kind"), e.get("fields") or {}
                if kind == "model_start":
                    started = parse_time(e["time"])
                elif kind == "model_usage":
                    st["steps"] += 1
                    st["input"] += fields.get("in", 0)
                    st["cached"] += fields.get("cached", 0)
                    st["output"] += fields.get("out", 0)
                    if started:
                        st["model_s"] += (parse_time(e["time"]) - started).total_seconds()
                        started = None
                elif kind == "tool_end":
                    st["tool_calls"] += 1
                    st["tool_s"] += fields.get("duration_ms", 0) / 1000.0
                    if fields.get("name", "").startswith("delegate"):
                        st["delegations"] += 1
    return st


def run_once(task, args, run_no):
    work = tempfile.mkdtemp(prefix="wombat-speed-")
    home = tempfile.mkdtemp(prefix="wombat-speed-home-")
    result = dict(task=task["id"], run=run_no, passed=False, error="")
    try:
        if task.get("fixture"):
            shutil.copytree(os.path.join(task["_dir"], task["fixture"]), work, dirs_exist_ok=True)
        for rel, content in (task.get("files") or {}).items():
            path = os.path.join(work, rel)
            os.makedirs(os.path.dirname(path), exist_ok=True)
            with open(path, "w") as f:
                f.write(content)
        for cmd in task.get("setup") or []:
            code, out = sh(cmd, work, 120)
            if code != 0:
                result["error"] = "setup failed: " + out[-300:]
                return result
        before = test_digest(work)

        env = dict(os.environ, WOMBAT_HOME=home)
        cmd = [args.wombat, "run", "--yolo", "-p", args.provider]
        if args.model:
            cmd += ["-m", args.model]
        cmd.append(task["prompt"])
        timeout = task.get("timeout_seconds", 420)
        t0 = time.monotonic()
        try:
            p = subprocess.run(cmd, cwd=work, env=env, capture_output=True, text=True, errors="replace", timeout=timeout)
            agent_ok = p.returncode == 0
            transcript = p.stdout + p.stderr
        except subprocess.TimeoutExpired:
            agent_ok, transcript = False, "timeout"
        result["wall_s"] = round(time.monotonic() - t0, 2)

        checks_ok = True
        for check in task.get("check") or []:
            code, out = sh(check, work, task.get("command_timeout_seconds", 120))
            if code != 0:
                checks_ok = False
                result["error"] = "check failed: " + check
                break
        tests_ok = test_digest(work) == before
        if not tests_ok:
            result["error"] = "tests were modified"
        if not agent_ok and not result["error"]:
            result["error"] = "agent failed: " + transcript.strip().splitlines()[-1][:200] if transcript.strip() else "agent failed"
        result["passed"] = agent_ok and checks_ok and tests_ok
        result.update(session_stats(home))
        return result
    finally:
        if not args.keep:
            shutil.rmtree(work, ignore_errors=True)
            shutil.rmtree(home, ignore_errors=True)


def pct(values, q):
    if not values:
        return 0.0
    values = sorted(values)
    k = (len(values) - 1) * q
    lo, hi = int(k), min(int(k) + 1, len(values) - 1)
    return values[lo] + (values[hi] - values[lo]) * (k - lo)


def summarize(results):
    n = len(results)
    passed = sum(r["passed"] for r in results)
    walls = [r.get("wall_s", 0) for r in results]
    total = lambda k: sum(r.get(k, 0) for r in results)
    inp = total("input")
    return dict(
        runs=n, passed=passed, pass_rate=round(passed / n, 3) if n else 0,
        wall_p50=round(pct(walls, 0.5), 2), wall_p90=round(pct(walls, 0.9), 2),
        wall_total=round(sum(walls), 1),
        model_s=round(total("model_s"), 1), tool_s=round(total("tool_s"), 1),
        steps=total("steps"), tool_calls=total("tool_calls"), delegations=total("delegations"),
        input=inp, cached=total("cached"), output=total("output"),
        cache_ratio=round(total("cached") / inp, 3) if inp else 0,
    )


def compare(a_path, b_path):
    a, b = json.load(open(a_path)), json.load(open(b_path))
    sa, sb = a["summary"], b["summary"]
    print(f"| metric | {a['label']} | {b['label']} | change |")
    print("|---|---:|---:|---:|")
    for key in ["pass_rate", "wall_p50", "wall_p90", "wall_total", "model_s", "tool_s",
                "steps", "tool_calls", "delegations", "input", "cached", "output", "cache_ratio"]:
        va, vb = sa.get(key, 0), sb.get(key, 0)
        change = f"{(vb - va) / va * 100:+.0f}%" if va else "n/a"
        print(f"| {key} | {va} | {vb} | {change} |")
    print()
    print("| task | " + a["label"] + " pass | " + b["label"] + " pass | " + a["label"] + " wall p50 | " + b["label"] + " wall p50 |")
    print("|---|---:|---:|---:|---:|")
    tasks = sorted({r["task"] for r in a["results"]} | {r["task"] for r in b["results"]})
    for t in tasks:
        ra = [r for r in a["results"] if r["task"] == t]
        rb = [r for r in b["results"] if r["task"] == t]
        pa = f"{sum(r['passed'] for r in ra)}/{len(ra)}"
        pb = f"{sum(r['passed'] for r in rb)}/{len(rb)}"
        wa = round(statistics.median([r.get('wall_s', 0) for r in ra]), 1) if ra else 0
        wb = round(statistics.median([r.get('wall_s', 0) for r in rb]), 1) if rb else 0
        print(f"| {t} | {pa} | {pb} | {wa} | {wb} |")


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--wombat", default="wombat")
    ap.add_argument("--tasks", default="eval/tasks")
    ap.add_argument("--task", action="append", default=[], help="only tasks whose id contains this (repeatable)")
    ap.add_argument("--provider", default="")
    ap.add_argument("--model", default="")
    ap.add_argument("--repeats", type=int, default=1)
    ap.add_argument("--jobs", type=int, default=3)
    ap.add_argument("--label", default="")
    ap.add_argument("--out", default="")
    ap.add_argument("--keep", action="store_true", help="keep workspaces for inspection")
    ap.add_argument("--compare", nargs=2, metavar=("A", "B"))
    args = ap.parse_args()
    if args.compare:
        compare(*args.compare)
        return
    tasks = load_tasks(args.tasks, args.task)
    jobs = [(t, r) for r in range(1, args.repeats + 1) for t in tasks]
    results = []
    with cf.ThreadPoolExecutor(max_workers=args.jobs) as pool:
        futures = {pool.submit(run_once, t, args, r): (t["id"], r) for t, r in jobs}
        for fut in cf.as_completed(futures):
            res = fut.result()
            results.append(res)
            mark = "pass" if res["passed"] else "FAIL"
            print(f"{mark} {res['task']} #{res['run']} {res.get('wall_s', 0)}s {res.get('error', '')}", flush=True)
    results.sort(key=lambda r: (r["task"], r["run"]))
    report = dict(label=args.label or os.path.basename(args.wombat), provider=args.provider,
                  model=args.model, date=dt.date.today().isoformat(), summary=summarize(results),
                  results=results)
    print(json.dumps(report["summary"], indent=2))
    if args.out:
        with open(args.out, "w") as f:
            json.dump(report, f, indent=2)
    sys.exit(0 if report["summary"]["passed"] == len(results) else 1)


if __name__ == "__main__":
    main()
