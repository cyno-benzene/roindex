#!/usr/bin/env python3
"""Generate a synthetic SQLite index and measure search latency via roindex.

Python is used here only for test data generation and benchmarking; the
roindex binary itself has zero Python dependency.
"""

import argparse
import json
import os
import random
import sqlite3
import statistics
import subprocess
import tempfile
import time
import urllib.parse
import urllib.request


WORDS = [
    "invoice", "quarterly", "budget", "payroll", "contract", "ledger",
    "backup", "archive", "report", "audit", "schema", "diagram",
    "proposal", "receipt", "statement", "forecast", "summary", "notes",
]
EXTS = ["pdf", "xlsx", "docx", "csv", "txt", "log", "png", "zip", "sql", "json"]


def populate(db_path: str, n_files: int, n_dirs: int) -> None:
    conn = sqlite3.connect(db_path)
    conn.execute("PRAGMA synchronous = OFF")
    conn.execute("PRAGMA journal_mode = WAL")
    now = int(time.time())

    # Insert 2 roots across 2 agents.
    conn.executemany(
        "INSERT INTO roots (agent, name, path, source_id, created_at, last_success_at) VALUES (?,?,?,?,?,?)",
        [
            ("vm-01", "finance", "/mnt/finance", "cifs //fs/finance", now, now),
            ("vm-02", "archive", "/mnt/archive", "cifs //fs/archive", now, now),
        ],
    )
    dir_rows = []
    for i in range(n_dirs):
        root_id = 1 if i % 2 == 0 else 2
        rel = f"dept_{i % 50}/year_{2020 + (i % 7)}/folder_{i}"
        dir_rows.append((root_id, 0, rel, rel, "synth"))
    conn.executemany(
        "INSERT INTO dirs (root_id, parent_id, rel_path, path_folded, listing_hash) VALUES (?,?,?,?,?)",
        dir_rows,
    )
    conn.commit()

    rng = random.Random(42)
    batch = []
    t0 = time.time()
    for i in range(n_files):
        dir_id = (i % n_dirs) + 1
        root_id = 1 if (dir_id - 1) % 2 == 0 else 2
        w1 = WORDS[i % len(WORDS)]
        w2 = WORDS[(i * 7) % len(WORDS)]
        ext = EXTS[i % len(EXTS)]
        name = f"{w1}_{w2}_{i:07d}.{ext}"
        batch.append((root_id, dir_id, name, name, ext, rng.randint(100, 10_000_000), now * 10**9, now, now))
        if len(batch) == 20_000:
            conn.executemany(
                "INSERT INTO files (root_id, dir_id, name, name_folded, ext, size, mtime_ns, first_seen_at, changed_at) VALUES (?,?,?,?,?,?,?,?,?)",
                batch,
            )
            conn.commit()
            batch.clear()
    if batch:
        conn.executemany(
            "INSERT INTO files (root_id, dir_id, name, name_folded, ext, size, mtime_ns, first_seen_at, changed_at) VALUES (?,?,?,?,?,?,?,?,?)",
            batch,
        )
        conn.commit()
    conn.close()
    print(f"populated {n_files:,} files in {time.time() - t0:.1f}s ({os.path.getsize(db_path) / 1e6:.1f} MB)")


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--binary", default="./roindex.exe")
    ap.add_argument("--files", type=int, default=200_000)
    ap.add_argument("--dirs", type=int, default=4_000)
    args = ap.parse_args()

    with tempfile.TemporaryDirectory() as td:
        db = os.path.join(td, "bench.db")
        dsn = "sqlite://" + db.replace("\\", "/")
        # Run migrations via `config check` (no roots needed).
        cfg = os.path.join(td, "cfg.yaml")
        open(cfg, "w").write(f"database:\n  dsn: {dsn}\napi:\n  listen: 127.0.0.1:18089\n")
        subprocess.run([args.binary, "--config", cfg, "config", "check"], check=True)
        populate(db, args.files, args.dirs)

        out = subprocess.check_output(
            [args.binary, "--config", cfg, "apikey", "create", "--label", "bench", "--role", "read"],
            text=True,
        )
        tok = [l.split()[1] for l in out.splitlines() if l.startswith("token:")][0]
        srv = subprocess.Popen([args.binary, "--config", cfg, "api"], stderr=subprocess.DEVNULL)
        try:
            for _ in range(50):
                try:
                    urllib.request.urlopen("http://127.0.0.1:18089/healthz", timeout=1)
                    break
                except Exception:
                    time.sleep(0.1)

            queries = [
                {"q": "invoice 001234"},
                {"q": "quarterly", "ext": "pdf"},
                {"q": "budget", "path_prefix": "dept_7/year_2025"},
                {"q": "01999", "root": "archive"},
                {"name": "*_005000*.pdf"},
            ]
            latencies = []
            for q in queries * 5:
                url = "http://127.0.0.1:18089/api/v1/search?" + urllib.parse.urlencode({**q, "limit": "50"})
                req = urllib.request.Request(url, headers={"Authorization": "Bearer " + tok})
                t0 = time.perf_counter()
                json.loads(urllib.request.urlopen(req, timeout=10).read())
                latencies.append((time.perf_counter() - t0) * 1000)
            latencies.sort()
            p50 = statistics.median(latencies)
            p95 = latencies[int(0.95 * len(latencies)) - 1]
            print(f"API search ({args.files:,} files): p50={p50:.1f}ms p95={p95:.1f}ms")
        finally:
            srv.terminate()
            srv.wait(timeout=5)


if __name__ == "__main__":
    main()
