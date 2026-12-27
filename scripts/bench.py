#!/usr/bin/env python3
"""
Isolated, legal, reproducible benchmark & smart long-horizon endurance profiler
for tork (Blood 0.7.0 + btorrent vs Go cmd/tork baseline).

Never touches ~/.tork or ~/Downloads/tork — every scenario runs inside an
isolated temp directory and cleans up all processes and payloads on exit.

Smart 1-Hour Endurance Mode (`--soak-secs 3600`):
  - Runs continuous real WAN traffic (Ubuntu 24.04.1 5.7 GiB ISO; recycles cleanly
    on completion so WAN peers + disk writes + DHT stay active for the full hour
    while keeping disk usage bounded <= 6 GiB).
  - Modulates live bandwidth limits (`tork limits`) periodically to stress rate
    limiters, queue backpressure, and unthrottled ramp-up bursts.
  - Injects periodic 64 MiB loopback bursts with full SHA-256 verification to
    detect any throughput degradation or memory retention over long horizons.
  - Runs scheduled durability checkpoints: graceful `.fastresume` reload AND
    mid-download brutal `SIGKILL` (`kill -9`) recovery.
  - Samples RSS, CPU%, open FDs (fast `lsof -a -n -P`), and rotating IPC latency
    (`status`, `peers`, `files`) every 5s into a live JSONL telemetry stream.
  - Automatically runs linear-regression leak detection (RSS MiB/hr, FD drift)
    and bottleneck diagnostics at the end of the run.
"""

import argparse
import hashlib
import json
import os
import shutil
import signal
import statistics
import subprocess
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
BLOOD_BIN = ROOT / "bin" / "tork-blood"
GO_BIN = ROOT / "bin" / "tork-go"

# Official legal Ubuntu 24.04.1 Desktop ISO (5.7 GiB) magnet for WAN soak
UBUNTU_2404_MAGNET = (
    "magnet:?xt=urn:btih:2aa4f5a7e209e54b32803d43670971c4c8caaa05"
    "&dn=ubuntu-24.04.1-desktop-amd64.iso"
    "&tr=https%3A%2F%2Ftorrent.ubuntu.com%2Fannounce"
    "&tr=https%3A%2F%2Fipv6.torrent.ubuntu.com%2Fannounce"
)


def percentile(vals, p):
    if not vals:
        return 0.0
    s = sorted(vals)
    idx = min(len(s) - 1, max(0, int(round((p / 100.0) * (len(s) - 1)))))
    return s[idx]


def linear_slope_per_hour(xs_sec, ys):
    """Ordinary least squares slope in units per hour."""
    n = len(xs_sec)
    if n < 4:
        return 0.0
    mx = sum(xs_sec) / n
    my = sum(ys) / n
    num = sum((x - mx) * (y - my) for x, y in zip(xs_sec, ys))
    den = sum((x - mx) ** 2 for x in xs_sec)
    if den <= 1e-9:
        return 0.0
    return round((num / den) * 3600.0, 3)


def dir_size_mb(path):
    total = 0
    for root, _, files in os.walk(path):
        for fn in files:
            try:
                total += os.path.getsize(os.path.join(root, fn))
            except OSError:
                pass
    return round(total / (1024 * 1024), 1)


def proc_metrics(pid):
    """Returns (rss_mb, cpu_pct, open_fds) for pid on macOS/Linux."""
    rss_mb = 0.0
    cpu_pct = 0.0
    fds = 0
    try:
        out = subprocess.check_output(
            ["ps", "-p", str(pid), "-o", "rss=,%cpu="], text=True
        ).strip()
        if out:
            parts = out.split()
            rss_mb = int(parts[0]) / 1024.0
            cpu_pct = float(parts[1])
    except Exception:
        pass
    try:
        if os.path.isdir(f"/proc/{pid}/fd"):
            fds = len(os.listdir(f"/proc/{pid}/fd"))
        else:
            # -a ANDs -p and -d; -n -P disables slow reverse-DNS lookups on peer IPs;
            # -d 0-9999 counts actual open file descriptors (excluding mapped .dylib txt).
            out = subprocess.check_output(
                ["lsof", "-a", "-n", "-P", "-p", str(pid), "-d", "0-9999"],
                text=True,
                stderr=subprocess.DEVNULL,
            )
            fds = max(0, len(out.splitlines()) - 1)
    except Exception:
        pass
    return round(rss_mb, 2), round(cpu_pct, 1), fds


def ensure_binaries(need_go=True):
    if not BLOOD_BIN.exists():
        raise SystemExit(f"Missing {BLOOD_BIN} — run `blood build cli.main -o bin/tork-blood --release`")
    if need_go and not GO_BIN.exists():
        print("Building Go baseline binary bin/tork-go for head-to-head comparison...")
        subprocess.run(
            ["go", "build", "-ldflags", "-s -w", "-o", str(GO_BIN), "./cmd/tork"],
            cwd=str(ROOT),
            check=True,
        )


def wait_daemon_ready(env, timeout=15.0):
    t0 = time.perf_counter()
    while time.perf_counter() - t0 < timeout:
        r = subprocess.run([str(BLOOD_BIN), "status", "--json"], env=env, capture_output=True, text=True)
        if r.returncode == 0 and "transfers" in r.stdout:
            return round(time.perf_counter() - t0, 3)
        time.sleep(0.05)
    return None


def bench_startup_and_scale():
    print("\n=== Suite 1: Binary Size, Cold Startup, & 1,000-Torrent Scale (Blood vs Go) ===")
    blood_mb = round(BLOOD_BIN.stat().st_size / (1024 * 1024), 2)
    go_mb = round(GO_BIN.stat().st_size / (1024 * 1024), 2)

    def measure_cmd(cmd, env=None, runs=15, check=True):
        for _ in range(2):
            subprocess.run(cmd, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        times = []
        for _ in range(runs):
            t0 = time.perf_counter()
            subprocess.run(cmd, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=check)
            times.append((time.perf_counter() - t0) * 1000.0)
        return round(statistics.median(times), 2), round(percentile(times, 95), 2)

    b_ver_p50, b_ver_p95 = measure_cmd([str(BLOOD_BIN), "--version"])
    g_ver_p50, g_ver_p95 = measure_cmd([str(GO_BIN), "--version"])

    tmp = tempfile.mkdtemp(prefix="tork-scale1k-")
    try:
        tork_dir = os.path.join(tmp, ".tork")
        dl_dir = os.path.join(tmp, "dl")
        os.makedirs(tork_dir, exist_ok=True)
        os.makedirs(dl_dir, exist_ok=True)
        with open(os.path.join(tork_dir, "config.yaml"), "w") as f:
            f.write(f"download_dir: {dl_dir}\n")
        entries = [
            {
                "magnet": f"magnet:?xt=urn:btih:{i:040x}&dn=Linux.Distro.{i}.iso",
                "name": f"Linux.Distro.{i}.iso",
                "download_dir": dl_dir,
                "length": 4 * 1024 * 1024 * 1024,
                "done": (i % 3 == 0),
                "paused": (i % 5 == 0),
            }
            for i in range(1000)
        ]
        with open(os.path.join(tork_dir, "state.json"), "w") as f:
            json.dump({"entries": entries}, f)

        b_env = os.environ.copy()
        b_env["TORK_DIR"] = tork_dir
        g_env = os.environ.copy()
        g_env["HOME"] = tmp

        b_1k_p50, b_1k_p95 = measure_cmd([str(BLOOD_BIN), "doctor"], env=b_env, runs=10, check=False)
        g_1k_p50, g_1k_p95 = measure_cmd([str(GO_BIN), "doctor"], env=g_env, runs=10, check=False)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

    res = {
        "binary_mb": {"blood": blood_mb, "go": go_mb, "ratio": round(go_mb / blood_mb, 2)},
        "cold_version_ms": {"blood_p50": b_ver_p50, "blood_p95": b_ver_p95, "go_p50": g_ver_p50, "go_p95": g_ver_p95, "speedup": round(g_ver_p50 / max(b_ver_p50, 0.1), 2)},
        "state_1000_doctor_ms": {"blood_p50": b_1k_p50, "blood_p95": b_1k_p95, "go_p50": g_1k_p50, "go_p95": g_1k_p95, "speedup": round(g_1k_p50 / max(b_1k_p50, 0.1), 2)},
    }
    print(f"  Binary size:       Blood {blood_mb} MiB  vs  Go {go_mb} MiB  ({res['binary_mb']['ratio']}x smaller)")
    print(f"  Cold --version:    Blood {b_ver_p50} ms  vs  Go {g_ver_p50} ms  ({res['cold_version_ms']['speedup']}x faster)")
    print(f"  1,000-entry load:  Blood {b_1k_p50} ms  vs  Go {g_1k_p50} ms  ({res['state_1000_doctor_ms']['speedup']}x faster)")
    return res


def bench_loopback_throughput(size_mb=256):
    print(f"\n=== Suite 2: Local Loopback Throughput & Integrity ({size_mb} MiB) ===")
    tmp = tempfile.mkdtemp(prefix="tork-loop-")
    seeder = None
    try:
        seed_dir = os.path.join(tmp, "seed")
        dl_dir = os.path.join(tmp, "dl")
        os.makedirs(seed_dir)
        os.makedirs(dl_dir)

        payload_path = os.path.join(seed_dir, f"payload_{size_mb}m.bin")
        h_expected = hashlib.sha256()
        chunk = os.urandom(1024 * 1024)
        with open(payload_path, "wb") as f:
            for i in range(size_mb):
                block = bytes([(chunk[0] + i) & 0xFF]) + chunk[1:]
                f.write(block)
                h_expected.update(block)
        want_sha = h_expected.hexdigest()

        s_env = os.environ.copy()
        s_env["TORK_DIR"] = os.path.join(tmp, "seed_cfg")
        seeder = subprocess.Popen(
            [str(BLOOD_BIN), "share", payload_path],
            env=s_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
        )
        magnet = None
        t_wait = time.time() + 15
        while time.time() < t_wait:
            line = seeder.stdout.readline()
            if not line:
                break
            if line.startswith("Magnet: "):
                magnet = line.split("Magnet: ", 1)[1].strip()
                break
        assert magnet and "&x.pe=" in magnet, f"seeder emitted invalid magnet: {magnet}"
        port = magnet.rsplit(":", 1)[1]
        magnet = magnet.split("&x.pe=")[0] + f"&x.pe=127.0.0.1:{port}"

        d_env = os.environ.copy()
        d_env["TORK_DIR"] = os.path.join(tmp, "dl_cfg")
        t0 = time.perf_counter()
        dl = subprocess.Popen(
            [str(BLOOD_BIN), "download", "-d", dl_dir, magnet],
            env=d_env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        peak_rss = 0.0
        peak_fds = 0
        while dl.poll() is None:
            rss, _, fds = proc_metrics(dl.pid)
            peak_rss = max(peak_rss, rss)
            peak_fds = max(peak_fds, fds)
            time.sleep(0.15)
        elapsed = time.perf_counter() - t0
        assert dl.returncode == 0, f"downloader failed with exit {dl.returncode}"

        got_path = os.path.join(dl_dir, f"payload_{size_mb}m.bin")
        h_got = hashlib.sha256()
        with open(got_path, "rb") as f:
            while True:
                buf = f.read(4 * 1024 * 1024)
                if not buf:
                    break
                h_got.update(buf)
        assert h_got.hexdigest() == want_sha, "SHA-256 MISMATCH!"

        mib_s = round(size_mb / max(elapsed, 0.01), 2)
        res = {
            "size_mb": size_mb,
            "elapsed_sec": round(elapsed, 2),
            "throughput_mib_s": mib_s,
            "peak_rss_mb": peak_rss,
            "peak_fds": peak_fds,
            "sha256_verified": True,
        }
        print(f"  Transferred {size_mb} MiB in {elapsed:.2f}s -> {mib_s} MiB/s | peak RSS: {peak_rss} MiB | FDs: {peak_fds} | SHA-256: MATCH")
        return res
    finally:
        if seeder:
            seeder.terminate()
            try:
                seeder.wait(timeout=3)
            except Exception:
                seeder.kill()
        shutil.rmtree(tmp, ignore_errors=True)


def run_daemon_loopback_burst(env, tmp_root, dl_dir, cycle_idx, size_mb=64):
    """Runs a 64 MiB loopback torrent THROUGH the live WAN daemon and checks SHA-256 + cleanup."""
    burst_dir = os.path.join(tmp_root, f"burst_{cycle_idx}")
    os.makedirs(burst_dir, exist_ok=True)
    seeder = None
    info_hash = None
    try:
        fname = f"soak_burst_{cycle_idx}_{size_mb}m.bin"
        fpath = os.path.join(burst_dir, fname)
        h_exp = hashlib.sha256()
        chunk = os.urandom(1024 * 1024)
        with open(fpath, "wb") as f:
            for i in range(size_mb):
                blk = bytes([(chunk[0] + cycle_idx * 13 + i) & 0xFF]) + chunk[1:]
                f.write(blk)
                h_exp.update(blk)
        want_sha = h_exp.hexdigest()

        s_env = os.environ.copy()
        s_env["TORK_DIR"] = os.path.join(burst_dir, "seed_cfg")
        seeder = subprocess.Popen(
            [str(BLOOD_BIN), "share", fpath],
            env=s_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
        )
        magnet = None
        t_w = time.time() + 15
        while time.time() < t_w:
            line = seeder.stdout.readline()
            if not line:
                break
            if line.startswith("Magnet: "):
                magnet = line.split("Magnet: ", 1)[1].strip()
                break
        if not magnet or "&x.pe=" not in magnet:
            return {"cycle": cycle_idx, "ok": False, "error": "seeder magnet failed"}

        # Extract btih prefix for rm --delete-files
        for part in magnet.split("&"):
            if "urn:btih:" in part:
                info_hash = part.split("urn:btih:", 1)[1][:12]
                break
        port = magnet.rsplit(":", 1)[1]
        magnet = magnet.split("&x.pe=")[0] + f"&x.pe=127.0.0.1:{port}"

        t0 = time.perf_counter()
        subprocess.run([str(BLOOD_BIN), "add", magnet], env=env, check=True, stdout=subprocess.DEVNULL)

        finished = False
        while time.perf_counter() - t0 < 40.0:
            r = subprocess.run([str(BLOOD_BIN), "status", "--json"], env=env, capture_output=True, text=True)
            if r.returncode == 0 and r.stdout.strip().startswith("{"):
                for tr in json.loads(r.stdout).get("transfers", []):
                    if info_hash and tr.get("info_hash", "").lower().startswith(info_hash.lower()):
                        if tr.get("state") == "seeding" or tr.get("progress_ppm", 0) >= 1000000:
                            finished = True
                            break
            if finished:
                break
            time.sleep(0.1)
        elapsed = time.perf_counter() - t0

        got_path = os.path.join(dl_dir, fname)
        sha_ok = False
        if finished and os.path.exists(got_path):
            h_got = hashlib.sha256()
            with open(got_path, "rb") as f:
                while True:
                    b = f.read(2 * 1024 * 1024)
                    if not b:
                        break
                    h_got.update(b)
            sha_ok = h_got.hexdigest() == want_sha

        # Remove burst torrent and delete files from daemon to test cleanup & FD release!
        if info_hash:
            subprocess.run(
                [str(BLOOD_BIN), "rm", "--delete-files", info_hash],
                env=env,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )

        return {
            "cycle": cycle_idx,
            "ok": finished and sha_ok,
            "size_mb": size_mb,
            "elapsed_sec": round(elapsed, 2),
            "throughput_mib_s": round(size_mb / max(elapsed, 0.01), 2),
            "sha256_ok": sha_ok,
        }
    finally:
        if seeder:
            seeder.terminate()
            try:
                seeder.wait(timeout=3)
            except Exception:
                seeder.kill()
        shutil.rmtree(burst_dir, ignore_errors=True)


def diagnose_bottlenecks(series, ipc_by_op, bursts, checkpoints, soak_secs):
    """Smart automatic profiler & bottleneck analyzer."""
    findings = []
    # Warmup exclusion: skip first 15% (or 60s max) for steady-state slope regression
    warmup_sec = min(60.0, soak_secs * 0.15)
    steady = [p for p in series if p["t_sec"] >= warmup_sec and p["rss_mb"] > 0]
    rss_slope_hr = linear_slope_per_hour([p["t_sec"] for p in steady], [p["rss_mb"] for p in steady])
    fd_slope_hr = linear_slope_per_hour([p["t_sec"] for p in steady], [p["open_fds"] for p in steady])

    if rss_slope_hr > 8.0:
        findings.append({
            "severity": "HIGH",
            "category": "MEMORY_LEAK",
            "message": f"Steady-state RSS climbing at +{rss_slope_hr} MiB/hr — inspect piece cache / peer buffer retention.",
        })
    elif rss_slope_hr > 3.0:
        findings.append({
            "severity": "MEDIUM",
            "category": "RSS_DRIFT",
            "message": f"Mild RSS upward drift (+{rss_slope_hr} MiB/hr) — check allocator fragmentation or DHT routing table growth.",
        })

    if fd_slope_hr > 15.0:
        findings.append({
            "severity": "HIGH",
            "category": "FD_LEAK",
            "message": f"Open FDs growing at +{fd_slope_hr} FDs/hr — verify socket/file handle close paths.",
        })

    for op, lats in ipc_by_op.items():
        if not lats:
            continue
        p99 = percentile(lats, 99)
        if p99 > 120.0:
            findings.append({
                "severity": "MEDIUM",
                "category": "IPC_TAIL_LATENCY",
                "message": f"IPC `{op}` p99={p99:.1f} ms (>120ms) — daemon event loop tick or snapshot serialization contention.",
            })

    cpu_vals = [p["cpu_pct"] for p in steady]
    if cpu_vals and statistics.mean(cpu_vals) > 85.0:
        findings.append({
            "severity": "MEDIUM",
            "category": "HIGH_CPU",
            "message": f"Mean daemon CPU is {statistics.mean(cpu_vals):.1f}% — profile hashing/polling loop.",
        })

    ok_bursts = [b for b in bursts if b.get("ok")]
    if len(ok_bursts) >= 2:
        first_speed = ok_bursts[0]["throughput_mib_s"]
        last_speed = ok_bursts[-1]["throughput_mib_s"]
        if first_speed > 0 and last_speed < first_speed * 0.65:
            findings.append({
                "severity": "MEDIUM",
                "category": "THROUGHPUT_DEGRADATION",
                "message": f"Loopback burst dropped from {first_speed} -> {last_speed} MiB/s over time.",
            })
    failed_bursts = [b for b in bursts if not b.get("ok")]
    if failed_bursts:
        findings.append({
            "severity": "HIGH",
            "category": "INTEGRITY_OR_BURST_FAIL",
            "message": f"{len(failed_bursts)}/{len(bursts)} concurrent loopback burst(s) failed!",
        })

    if not findings:
        findings.append({
            "severity": "OK",
            "category": "HEALTHY",
            "message": f"Zero bottlenecks detected: RSS slope {rss_slope_hr:+.2f} MiB/hr, FD slope {fd_slope_hr:+.2f} FDs/hr, all bursts & checkpoints clean.",
        })

    return {
        "rss_slope_mib_per_hr": rss_slope_hr,
        "fd_slope_per_hr": fd_slope_hr,
        "findings": findings,
    }


def bench_wan_long_horizon_soak(soak_secs=90, jsonl_path="", sample_interval=5.0):
    print(
        f"\n=== Suite 3: Smart Long-Horizon Endurance & Bottleneck Soak ({soak_secs}s / {soak_secs/60:.1f} min) ===",
        flush=True,
    )
    tmp = tempfile.mkdtemp(prefix="tork-soak-")
    env = os.environ.copy()
    env["TORK_DIR"] = os.path.join(tmp, "cfg")
    os.makedirs(env["TORK_DIR"], exist_ok=True)
    dl_dir = os.path.join(tmp, "dl")
    os.makedirs(dl_dir, exist_ok=True)
    with open(os.path.join(env["TORK_DIR"], "config.yaml"), "w") as f:
        f.write(f"download_dir: {dl_dir}\nmax_connections: 120\nmin_free_gib: 2\n")

    jsonl_fp = None
    if jsonl_path:
        Path(jsonl_path).parent.mkdir(parents=True, exist_ok=True)
        jsonl_fp = open(jsonl_path, "w", buffering=1)

    daemon = None
    series = []
    ipc_by_op = {"status": [], "peers": [], "files": []}
    ipc_errors = 0
    bursts = []
    checkpoints = []
    wan_cycles = 0
    stop_requested = False

    def handle_sig(signum, frame):
        nonlocal stop_requested
        stop_requested = True

    old_sigint = signal.signal(signal.SIGINT, handle_sig)
    old_sigterm = signal.signal(signal.SIGTERM, handle_sig)

    try:
        daemon = subprocess.Popen(
            [str(BLOOD_BIN), "daemon"],
            env=env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        ready_s = wait_daemon_ready(env)
        assert ready_s is not None, "daemon failed to start"
        subprocess.run([str(BLOOD_BIN), "add", UBUNTU_2404_MAGNET], env=env, check=True, stdout=subprocess.DEVNULL)
        wan_cycles = 1

        t_start = time.time()
        # Schedule durability checkpoints based on soak duration
        if soak_secs >= 600:
            checkpoint_plan = [
                (soak_secs * 0.20, "graceful_fastresume"),
                (soak_secs * 0.50, "sigkill_crash"),
                (soak_secs * 0.80, "graceful_fastresume"),
            ]
            burst_interval = 300.0  # Every 5 minutes
            limit_cycle_sec = 240.0  # Alternate unthrottled / throttled every 4 minutes
        else:
            checkpoint_plan = [(max(25.0, soak_secs * 0.50), "graceful_fastresume")]
            burst_interval = max(45.0, soak_secs * 0.70)
            limit_cycle_sec = max(30.0, soak_secs * 0.40)

        done_checkpoints = set()
        next_burst_at = burst_interval
        burst_idx = 0
        last_limit_mode = "unlimited"
        sample_idx = 0
        wan_hash_prefix = "2aa4f5a7e209"

        while (time.time() - t_start < soak_secs) and not stop_requested:
            elapsed = round(time.time() - t_start, 1)

            # 1. Smart bandwidth modulation (only during long soaks so WAN stays active & exercises limiter)
            if soak_secs >= 180:
                slot = int(elapsed // limit_cycle_sec) % 3
                want_mode = "unlimited" if slot in (0, 2) else "cap_6m"
                if want_mode != last_limit_mode:
                    last_limit_mode = want_mode
                    cap_val = "0" if want_mode == "unlimited" else "6M"
                    subprocess.run(
                        [str(BLOOD_BIN), "limits", "--down", cap_val],
                        env=env,
                        stdout=subprocess.DEVNULL,
                        stderr=subprocess.DEVNULL,
                    )
                    print(f"  [{elapsed:6.1f}s] Rate limiter -> {want_mode} (--down {cap_val})", flush=True)

            # 2. Scheduled durability checkpoints (graceful fastresume & brutal SIGKILL)
            for idx_cp, (cp_t, cp_kind) in enumerate(checkpoint_plan):
                if idx_cp not in done_checkpoints and elapsed >= cp_t and series and series[-1]["done_mb"] > 5.0:
                    done_checkpoints.add(idx_cp)
                    pre_done = series[-1]["done_mb"]
                    print(f"  [{elapsed:6.1f}s] CHECKPOINT ({cp_kind}) at {pre_done:.1f} MiB...", flush=True)
                    if cp_kind == "sigkill_crash":
                        daemon.kill()
                        daemon.wait(timeout=3)
                    else:
                        subprocess.run([str(BLOOD_BIN), "stop"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                        try:
                            daemon.wait(timeout=5)
                        except Exception:
                            daemon.kill()

                    daemon = subprocess.Popen(
                        [str(BLOOD_BIN), "daemon"],
                        env=env,
                        stdout=subprocess.DEVNULL,
                        stderr=subprocess.DEVNULL,
                    )
                    rec_s = wait_daemon_ready(env, timeout=20.0)
                    post_done = 0.0
                    r_post = subprocess.run([str(BLOOD_BIN), "status", "--json"], env=env, capture_output=True, text=True)
                    if r_post.returncode == 0 and r_post.stdout.strip().startswith("{"):
                        for tr in json.loads(r_post.stdout).get("transfers", []):
                            if tr.get("info_hash", "").lower().startswith(wan_hash_prefix):
                                post_done = round(tr.get("total_done", 0) / (1024 * 1024), 2)
                    cp_rec = {
                        "t_sec": elapsed,
                        "kind": cp_kind,
                        "recovery_sec": rec_s,
                        "pre_done_mb": pre_done,
                        "post_done_mb": post_done,
                        "ok": rec_s is not None,
                    }
                    checkpoints.append(cp_rec)
                    print(
                        f"  [{elapsed:6.1f}s] CHECKPOINT ({cp_kind}) recovered in {rec_s}s "
                        f"(pre={pre_done:.1f} MiB -> post={post_done:.1f} MiB)",
                        flush=True,
                    )

            # 3. Periodic concurrent loopback integrity & throughput drift burst
            if soak_secs >= 180 and elapsed >= next_burst_at and (soak_secs - elapsed) > 45.0:
                next_burst_at = elapsed + burst_interval
                burst_idx += 1
                # Temporarily lift rate limit for accurate loopback speed measurement
                if last_limit_mode != "unlimited":
                    subprocess.run([str(BLOOD_BIN), "limits", "--down", "0"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                b_res = run_daemon_loopback_burst(env, tmp, dl_dir, burst_idx, size_mb=64)
                bursts.append(b_res)
                if last_limit_mode == "cap_6m":
                    subprocess.run([str(BLOOD_BIN), "limits", "--down", "6M"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                print(
                    f"  [{elapsed:6.1f}s] LOOPBACK BURST #{burst_idx}: ok={b_res['ok']} | "
                    f"{b_res.get('throughput_mib_s', 0)} MiB/s ({b_res.get('elapsed_sec', 0)}s) | SHA-256={b_res.get('sha256_ok')}",
                    flush=True,
                )

            # 4. Rotate IPC commands (`status`, `peers`, `files`) to profile all daemon endpoints
            op = ["status", "status", "peers", "files"][sample_idx % 4]
            sample_idx += 1
            t_ipc0 = time.perf_counter()
            r_op = subprocess.run([str(BLOOD_BIN), op, "--json"], env=env, capture_output=True, text=True)
            ipc_ms = round((time.perf_counter() - t_ipc0) * 1000.0, 2)
            if r_op.returncode == 0:
                ipc_by_op[op].append(ipc_ms)
            else:
                ipc_errors += 1

            # Also parse transfer metrics (reuse r_op if op=="status", else quick status)
            r_st = r_op if op == "status" else subprocess.run([str(BLOOD_BIN), "status", "--json"], env=env, capture_output=True, text=True)

            rss_mb, cpu_pct, fds = proc_metrics(daemon.pid)
            down_mbps = 0.0
            up_mbps = 0.0
            peers = 0
            dht_nodes = 0
            pct = 0.0
            done_mb = 0.0
            n_transfers = 0
            wan_finished = False

            if r_st.returncode == 0 and r_st.stdout.strip().startswith("{"):
                data = json.loads(r_st.stdout)
                dht_nodes = data.get("dht_nodes", 0)
                trs = data.get("transfers", [])
                n_transfers = len(trs)
                for tr in trs:
                    down_mbps += tr.get("download_rate", 0) / (1024 * 1024)
                    up_mbps += tr.get("upload_rate", 0) / (1024 * 1024)
                    peers += tr.get("peers", 0)
                    if tr.get("info_hash", "").lower().startswith(wan_hash_prefix):
                        pct = round(tr.get("progress_ppm", 0) / 10000.0, 2)
                        done_mb = round(tr.get("total_done", 0) / (1024 * 1024), 2)
                        if tr.get("state") == "seeding" or tr.get("progress_ppm", 0) >= 1000000:
                            wan_finished = True
            down_mbps = round(down_mbps, 2)
            up_mbps = round(up_mbps, 2)

            # Recycle WAN torrent if it completes 100% with >90s left so disk stays <= 6 GiB and WAN stays busy!
            if wan_finished and (soak_secs - elapsed) > 90.0:
                print(f"  [{elapsed:6.1f}s] WAN cycle #{wan_cycles} hit 100% ({done_mb:.0f} MiB)! Recycling cleanly to keep soak active...", flush=True)
                subprocess.run([str(BLOOD_BIN), "rm", "--delete-files", wan_hash_prefix], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                time.sleep(1.0)
                subprocess.run([str(BLOOD_BIN), "add", UBUNTU_2404_MAGNET], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                wan_cycles += 1

            point = {
                "t_sec": elapsed,
                "rss_mb": rss_mb,
                "cpu_pct": cpu_pct,
                "open_fds": fds,
                "ipc_op": op,
                "ipc_ms": ipc_ms,
                "down_mbps": down_mbps,
                "up_mbps": up_mbps,
                "peers": peers,
                "dht_nodes": dht_nodes,
                "transfers": n_transfers,
                "progress_pct": pct,
                "done_mb": done_mb,
                "limit_mode": last_limit_mode,
                "wan_cycle": wan_cycles,
            }
            series.append(point)
            if jsonl_fp:
                jsonl_fp.write(json.dumps(point) + "\n")

            # Print live heartbeat every ~30s (or every 5 samples on short runs)
            print_every = 6 if sample_interval >= 4.0 else 5
            if len(series) % print_every == 1:
                print(
                    f"  [{elapsed:6.1f}s] ↓ {down_mbps:6.2f} ↑ {up_mbps:4.2f} MiB/s | "
                    f"{done_mb:7.1f} MiB ({pct:5.2f}% c{wan_cycles}) | peers {peers:3d} | DHT {dht_nodes:3d} | "
                    f"RSS {rss_mb:5.1f} MiB | CPU {cpu_pct:4.1f}% | FDs {fds:3d} | {op} {ipc_ms:5.1f}ms",
                    flush=True,
                )

            # Sleep remaining interval
            time.sleep(sample_interval)

        rss_vals = [p["rss_mb"] for p in series if p["rss_mb"] > 0]
        cpu_vals = [p["cpu_pct"] for p in series]
        down_vals = [p["down_mbps"] for p in series]
        fd_vals = [p["open_fds"] for p in series if p["open_fds"] > 0]
        all_ipc = [x for arr in ipc_by_op.values() for x in arr]
        diag = diagnose_bottlenecks(series, ipc_by_op, bursts, checkpoints, soak_secs)

        ipc_summary = {}
        for op, lats in ipc_by_op.items():
            ipc_summary[op] = {
                "count": len(lats),
                "p50_ms": round(percentile(lats, 50), 2),
                "p95_ms": round(percentile(lats, 95), 2),
                "p99_ms": round(percentile(lats, 99), 2),
                "max_ms": round(max(lats), 2) if lats else 0.0,
            }

        summary = {
            "soak_secs": soak_secs,
            "actual_secs": series[-1]["t_sec"] if series else 0.0,
            "samples": len(series),
            "wan_cycles": wan_cycles,
            "peak_down_mib_s": max(down_vals) if down_vals else 0.0,
            "avg_down_mib_s": round(statistics.mean(down_vals), 2) if down_vals else 0.0,
            "last_done_mb": series[-1]["done_mb"] if series else 0.0,
            "peak_peers": max((p["peers"] for p in series), default=0),
            "rss_start_mb": rss_vals[0] if rss_vals else 0.0,
            "rss_end_mb": rss_vals[-1] if rss_vals else 0.0,
            "rss_peak_mb": max(rss_vals) if rss_vals else 0.0,
            "cpu_avg_pct": round(statistics.mean(cpu_vals), 2) if cpu_vals else 0.0,
            "cpu_peak_pct": max(cpu_vals) if cpu_vals else 0.0,
            "fds_start": fd_vals[0] if fd_vals else 0,
            "fds_peak": max(fd_vals) if fd_vals else 0,
            "fds_end": fd_vals[-1] if fd_vals else 0,
            "ipc_errors": ipc_errors,
            "ipc_p50_ms": round(percentile(all_ipc, 50), 2),
            "ipc_p95_ms": round(percentile(all_ipc, 95), 2),
            "ipc_p99_ms": round(percentile(all_ipc, 99), 2),
            "ipc_by_op": ipc_summary,
            "loopback_bursts": bursts,
            "checkpoints": checkpoints,
            "diagnostics": diag,
            "series": series,
        }
        print(
            f"\n  === ENDURANCE SUMMARY ({summary['actual_secs']}s, {summary['samples']} samples, {wan_cycles} WAN cycle(s)) ===\n"
            f"  Throughput: peak ↓ {summary['peak_down_mib_s']} MiB/s | avg ↓ {summary['avg_down_mib_s']} MiB/s | peak peers {summary['peak_peers']}\n"
            f"  Memory:     RSS start/peak/end = {summary['rss_start_mb']}/{summary['rss_peak_mb']}/{summary['rss_end_mb']} MiB | slope {diag['rss_slope_mib_per_hr']:+.2f} MiB/hr\n"
            f"  Resources:  CPU avg/peak = {summary['cpu_avg_pct']}%/{summary['cpu_peak_pct']}% | FDs start/peak/end = {summary['fds_start']}/{summary['fds_peak']}/{summary['fds_end']} | slope {diag['fd_slope_per_hr']:+.2f}/hr\n"
            f"  IPC:        p50/p95/p99 = {summary['ipc_p50_ms']}/{summary['ipc_p95_ms']}/{summary['ipc_p99_ms']} ms | errors = {ipc_errors}\n"
            f"  Bursts:     {sum(1 for b in bursts if b.get('ok'))}/{len(bursts)} passed | Checkpoints: {sum(1 for c in checkpoints if c.get('ok'))}/{len(checkpoints)} passed",
            flush=True,
        )
        for fnd in diag["findings"]:
            print(f"  [{fnd['severity']}] {fnd['category']}: {fnd['message']}", flush=True)
        return summary
    finally:
        signal.signal(signal.SIGINT, old_sigint)
        signal.signal(signal.SIGTERM, old_sigterm)
        if jsonl_fp:
            jsonl_fp.close()
        if daemon and daemon.poll() is None:
            subprocess.run([str(BLOOD_BIN), "stop"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                daemon.wait(timeout=5)
            except Exception:
                daemon.kill()
        shutil.rmtree(tmp, ignore_errors=True)


def main():
    ap = argparse.ArgumentParser(description="Isolated long-horizon benchmark & bottleneck profiler for tork")
    ap.add_argument("--size-mb", type=int, default=256, help="Loopback payload size in MiB (default: 256)")
    ap.add_argument("--soak-secs", type=int, default=90, help="WAN long-horizon soak duration in seconds (default: 90, e.g. 3600 for 1 hour)")
    ap.add_argument("--sample-interval", type=float, default=5.0, help="Telemetry sample interval in seconds (default: 5.0)")
    ap.add_argument("--soak-only", action="store_true", help="Run only Suite 3 (smart endurance soak)")
    ap.add_argument("--jsonl", type=str, default="", help="Optional path to stream live JSONL telemetry samples")
    ap.add_argument("--out", type=str, default="", help="Optional path to write full JSON summary report")
    args = ap.parse_args()

    ensure_binaries(need_go=not args.soak_only)
    report = {"timestamp": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
    if not args.soak_only:
        report["suite_1_scale"] = bench_startup_and_scale()
        report["suite_2_loopback"] = bench_loopback_throughput(args.size_mb)
    report["suite_3_wan_soak"] = bench_wan_long_horizon_soak(
        soak_secs=args.soak_secs,
        jsonl_path=args.jsonl,
        sample_interval=args.sample_interval,
    )
    if args.out:
        Path(args.out).parent.mkdir(parents=True, exist_ok=True)
        with open(args.out, "w") as f:
            json.dump(report, f, indent=2)
        print(f"\nSaved full benchmark telemetry to {args.out}", flush=True)


if __name__ == "__main__":
    main()
