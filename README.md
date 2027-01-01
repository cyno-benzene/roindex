# <img src="docs/assets/logo.svg" alt="roindex logo" width="120" align="absmiddle"> roindex 
A Fast File Indexer & Search API written in Go

**roindex** (**r**ead-**o**nly **index**) is a lightweight, read-only file metadata indexer, change tracker, and authenticated search API written in Go. It indexes local drives, NTFS/ext4/XFS/Btrfs mounts, CIFS/SMB/NFS network shares, and FTP servers without ever opening your file contents.

It ships as a single static binary (`CGO_ENABLED=0`) and a hardened container image, with **SQLite** built in as the zero-dependency default database and **PostgreSQL** supported for multi-machine deployments. An optional minimal web search UI can be enabled with `--web-host` and `--port`.

- **Documentation (GitHub Pages):** [https://cyno-benzene.github.io/roindex/](https://cyno-benzene.github.io/roindex/)
- **Source:** [https://github.com/cyno-benzene/roindex](https://github.com/cyno-benzene/roindex)

---

## Key Features

- **Strictly read-only walking:** lists directories and reads attributes only. File contents are never opened.
- **Multi-protocol support:** indexes local filesystems (`ext4`, `xfs`, `btrfs`, `ntfs3`, `fuseblk`), network shares (`cifs`, `smb3`, `nfs`, `nfs4`), and remote FTP servers (`ftp://`, `MLSD` with `LIST` fallback).
- **Zero-write unchanged rescans:** hashes each directory listing so unchanged folders perform zero database writes.
- **Safety guards against index wipes:** verifies mount filesystem type and source (`/proc/self/mountinfo`), supports sentinel files, preserves unreadable subtrees, and holds mass deletions (>30% by default) until confirmed with `--accept-deletes`.
- **Pluggable search & storage:** decoupled `SearchEngine` (`name`, `path`, or `both` scope + pluggable `Ranker` hook) and a connector registry (`sqlite://` default, `postgres://` central).
- **Authenticated HTTP API & optional Web UI:** Bearer API keys (`roi_<id>_<secret>`, SHA-256 hashed at rest), per-root scoping, keyset pagination, Prometheus metrics, and a built-in zero-dependency search UI.

---

## Installation & Build

Requires Go 1.26+ (no C compiler needed because SQLite is pure Go):

```bash
go build -o roindex ./cmd/roindex
# Cross-compile static Linux binaries:
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o roindex-linux-amd64 ./cmd/roindex
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o roindex-linux-arm64 ./cmd/roindex
```

To install a published static binary on a RHEL VM, see the [RHEL installation guide](docs/rhel-install.md).
Pushing a `v*` tag builds Linux `amd64` and `arm64` release archives with SHA-256 checksums.

---

## Quick Start (SQLite, Local or Network Mount)

1. Copy [deploy/config.example.yaml](deploy/config.example.yaml) to `/etc/roindex/config.yaml` (or `roindex.yaml` on Windows) and configure your `roots`.
2. Validate config, mounts, and database (also runs migrations automatically):

```bash
roindex --config /etc/roindex/config.yaml config check
```

3. Run a dry-run walk, then build the initial index:

```bash
roindex --config /etc/roindex/config.yaml scan --dry-run --verbose
roindex --config /etc/roindex/config.yaml scan --verbose
```

Use `scan --verbose` to see each target and its settings, then live directory/file
counts, throughput, elapsed time, and an ETA estimated from the last completed
scan when available. First scans report ETA as unknown rather than guessing.

4. Create an API key (shown once):

```bash
roindex --config /etc/roindex/config.yaml apikey create --label "ops" --role read
# Restrict a key to specific roots:
roindex --config /etc/roindex/config.yaml apikey create --label "media" --role read --roots photos
```

5. Start the API server (with optional rescan `--interval` and embedded Web UI):

```bash
roindex --config /etc/roindex/config.yaml serve --interval 1h --web-host localhost --port 8081
```

6. Query from the CLI or HTTP API:

```bash
roindex --config /etc/roindex/config.yaml search --scope name quarterly
curl -H "Authorization: Bearer roi_..." \
  "http://127.0.0.1:8080/api/v1/search?q=quarterly&scope=name&ext=pdf&limit=25"
```

---

## Writing `config.yaml`

`roindex` reads settings with precedence: **CLI flags → `ROINDEX_*` env vars → YAML file → defaults**. Unknown YAML keys are rejected on startup.

```yaml
agent: host-01                              # Unique name for this machine (defaults to hostname)

database:
  dsn: sqlite:///var/lib/roindex/index.db   # Or postgres://roindex@db.internal:5432/roindex
  # dsn_file: /run/secrets/db_dsn           # Optional secret file (or ROINDEX_DATABASE_DSN_FILE)
  # schema: roindex                         # Optional PostgreSQL schema

api:
  listen: 127.0.0.1:8080                    # Use 0.0.0.0:8080 inside containers (ROINDEX_API_LISTEN)
  # tls_cert: /etc/roindex/tls.crt
  # tls_key: /etc/roindex/tls.key

scan:
  concurrency: 8                            # Parallel directory-listing workers per root
  max_concurrency: 32                       # Cap across all roots on this host
  interval: 6h                              # Default rescan interval (override with --interval)
  max_delete_ratio: 0.30                    # Hold removals if >30% would vanish
  min_delete_rows: 1000                     # Ratio guard applies only above this count
  retention: 720h                           # Purge soft-deleted rows after 30 days
  stall_timeout: 5m                         # Mark scan stalled if mount stops answering

roots:
  # Local disk (ext4 / xfs / btrfs) or NTFS mount (fuseblk for ntfs-3g, ntfs3 for kernel driver):
  - name: projects
    path: /home/you/Projects
    require_fstype: [ext4]
    require_source: /dev/nvme0n1p4
    exclude: ["**/.git/**"]

  # CIFS/SMB network share:
  - name: finance
    path: /mnt/finance
    require_fstype: [cifs, smb3]
    require_source: //fileserver/finance
    # sentinel: .roindex-mounted            # Optional marker file inside root
    exclude: ["**/~$*", "**/.snapshot/**"]
    interval: 1h

  # Remote FTP server (read-only MLSD with LIST fallback):
  - name: phone
    path: ftp://your-phone.local:2221/
    max_depth: 3
    concurrency: 1
```

Key notes:
- Keep SQLite database files on local disk and **outside** every scanned root (`roindex` rejects configs that place the DB inside a root).
- Use `findmnt <path>` or `cat /proc/self/mountinfo` on Linux to get exact `require_fstype` and `require_source` values (`ntfs-3g` reports `fuseblk`).
- See [deploy/config.example.yaml](deploy/config.example.yaml) for the full template.

## Configuration & Flags

Global flags work before or after the subcommand:

| Flag | Default | Purpose |
|---|---|---|
| `--config` | `/etc/roindex/config.yaml` | Path to YAML config file |
| `--dsn` | from config / `sqlite:///var/lib/roindex/index.db` | Override database DSN (`sqlite://` or `postgres://`) |
| `--listen` | `127.0.0.1:8080` | Override HTTP API listen address |
| `--interval` | from config / `6h` | Override rescan schedule interval across all roots |
| `--web-host` | `false` | Enable minimal embedded Web UI (`false`, `localhost`, `0.0.0.0`) |
| `--port` | `8081` | Port for the embedded Web UI |

Environment variables use the `ROINDEX_*` prefix (e.g. `ROINDEX_DATABASE_DSN`, `ROINDEX_DATABASE_DSN_FILE`, `ROINDEX_API_LISTEN`, `ROINDEX_SCAN_INTERVAL`).

---

## HTTP API Endpoints

| Endpoint | Role | Purpose |
|---|---|---|
| `GET /api/v1/search` | read | Search (`q`, `scope`, `name`, `path_prefix`, `ext`, `type`, `root`, `agent`, `min_size`, `max_size`, `modified_after`, `modified_before`, `include_deleted`, `sort`, `limit`, `cursor`, `count`) |
| `GET /api/v1/files/{id}` | read | Fetch one file record by ID |
| `GET /api/v1/roots` | read | List indexed roots and last successful scan timestamp |
| `GET /api/v1/scans` | read | Recent scan history and counts |
| `POST /api/v1/roots/{id}/scan` | admin | Queue an on-demand scan for the owning agent |
| `GET /healthz`, `/readyz` | none | Liveness and readiness probes |
| `GET /metrics` | admin | Prometheus metrics (`roindex_*`) |

---

## Benchmarks (Linux amd64, SQLite)

| Target | Protocol / FS | Concurrency | Dirs | Files | Time | Rate |
|---|---|---:|---:|---:|---:|---:|
| Local repository (`ext4`) | Local disk | 4 | 23 | 42 | 4 ms | 9,903/s |
| NTFS subtree (`Python314`) | `fuseblk` | 4 | 550 | 5,440 | 445 ms | 12,225/s |
| NTFS subtree (unchanged rescan) | `fuseblk` | 4 | 550 | 5,440 | 189 ms | 28,851/s |
| NTFS root (`max_depth: 3`) | `fuseblk` | 8 | 30,566 | 155,891 | 18.08 s | 8,623/s |
| Android phone (gentle pass, `max_depth: 2`) | FTP (`MLSD`) | 1 | 82 | 3,155 | 9.70 s | 325/s |
| Android phone (`max_depth: 3`) | FTP (`MLSD`) | 2 | 116 | 3,195 | 6.88 s | 464/s |

Combined SQLite database size (with FTS5 trigram indexes): **124 MB**. See [docs/benchmarks.md](docs/benchmarks.md) for details.

---

## Container / Podman Deployment

Build and run with Podman (mounts stay on the host and are bind-mounted `:ro,rslave`):

```bash
podman build -f deploy/Containerfile -t localhost/roindex:latest .
```

See [deploy/compose.yaml](deploy/compose.yaml), [deploy/roindex.container](deploy/roindex.container) (Podman Quadlet), and [deploy/roindex.service](deploy/roindex.service) (systemd).

---

## Documentation

Read the guides at [https://cyno-benzene.github.io/roindex/](https://cyno-benzene.github.io/roindex/) (source in [docs/](docs/index.md)).

---

## License

MIT License — see [LICENSE](LICENSE) for details.
