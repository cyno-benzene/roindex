# Getting Started

This guide helps you install roindex, pick a place to save its catalog, and run your first search.

### 1. What This Does (TL;DR)
This page shows you how to point roindex at your folders, build your first file list, and search it. You can run it on one computer with a single file or share one catalog across several computers.

### 2. How It Works (Step-by-Step)
1. **Pick a Storage Spot:** Choose SQLite (a single local filing-cabinet file) for one computer, or PostgreSQL (a shared filing-cabinet server) for multiple computers.
2. **List Your Folders:** Copy `deploy/config.example.yaml` and list the local drives, NTFS/CIFS network mounts, or FTP (a simple Wi-Fi file-listing service) addresses you want to track.
3. **Check Your Setup:** Run `config check` so roindex tests your settings, checks your mounts, and prepares the database.
4. **Build the First List:** Run a dry run first, then run a real `scan` to record every file label.
5. **Turn On Search:** Run `serve` to keep your catalog updated on a timer and answer searches over the network or in a browser.

### 3. Key Parts (The Building Blocks)
* **`deploy/config.example.yaml`** — Shows every setting you can change, from folder paths to repeat scan timers.
* **`--dsn`** — Tells roindex where to save the catalog using a `sqlite://` file path or a `postgres://` server address.
* **`--interval`** — Sets how often roindex re-checks your folders, much like a cron job (an automatic alarm clock for repeat tasks).
* **`--web-host` and `--port`** — Turns on the tiny built-in web search page and picks the address and door number it listens on.
* **`internal/api`** — Serves fast search answers to scripts or apps that pass a valid secret key.
* **`internal/web`** — Shows a clean search box in your browser when you turn on `--web-host`.

Run a **single-computer setup** with SQLite like this:

```bash
roindex --config config.yaml --dsn sqlite:///var/lib/roindex/index.db config check
roindex --config config.yaml scan --dry-run --verbose
roindex --config config.yaml scan --verbose
roindex --config config.yaml serve --interval 1h --web-host localhost --port 8081
```

Add `--verbose` to a one-shot scan to see the target, scan settings, live
directory/file counts and throughput. ETA is estimated from the previous
completed scan when one is available; it is shown as unknown for a first scan.

For a **shared team setup**, point `--dsn` to PostgreSQL (a shared filing-cabinet server):

```bash
roindex --config config.yaml --dsn postgres://roindex@db.internal:5432/roindex agent
roindex --config config.yaml --dsn postgres://roindex@db.internal:5432/roindex api --web-host localhost --port 8081
```

### Writing `config.yaml`
Your `config.yaml` file tells roindex where to store its catalog and which folders to watch. Unknown field names stop startup so typos never slip by.

* **`agent`** — A short name for this computer (defaults to the machine name).
* **`database.dsn`** — Where the catalog lives (`sqlite:///path/to/index.db` or `postgres://user@host/db`). Keep SQLite files on a local disk, never inside a watched folder.
* **`api.listen`** — The address and port for search requests (defaults to `127.0.0.1:8080`).
* **`scan`** — Shared rules like `concurrency` (parallel workers), `interval` (repeat timer), and `max_delete_ratio` (safety limit that pauses big deletions).
* **`roots`** — One entry per folder, drive, or FTP address with a unique `name` and `path`.

A minimal **local drive** config looks like this:

```yaml
database:
  dsn: sqlite:///var/lib/roindex/index.db
roots:
  - name: projects
    path: /home/you/Projects
    require_fstype: [ext4]
```

Add a **network share** (CIFS/SMB) or **NTFS drive** by matching its system name and source:

```yaml
roots:
  - name: finance
    path: /mnt/finance
    require_fstype: [cifs, smb3]
    require_source: //fileserver/finance
```

Add an **FTP server** (like a phone over Wi-Fi) with `ftp://` and a gentle worker count:

```yaml
roots:
  - name: phone
    path: ftp://your-phone.local:2221/
    max_depth: 3
    concurrency: 1
```

### 4. Common Questions & Troubleshooting
* **Windows or network mounts (NTFS/CIFS) fail the check:** Check the exact drive type reported by your system and update `require_fstype` and `require_source` in your config file.
* **The browser page says the port collides:** Pick a different number for `--port` so it does not match your `--listen` API address (by default `127.0.0.1:8080`).
* **A phone FTP scan feels slow or drops:** Lower `concurrency` to `1` in your config file so you send only one request at a time over Wi-Fi.
