# roindex

**roindex** helps you find any file across your drives, network folders, and phone without opening those files.

- [Getting Started](getting-started.md) — set up and run roindex in minutes.
- [Install on a RHEL VM](rhel-install.md) — install a release binary as a systemd service.
- [Benchmarks](benchmarks.md) — real speed tests from local drives, Windows partitions, and a phone.

### 1. What This Does (TL;DR)
roindex builds a fast, searchable phonebook of all your files by looking only at their names, sizes, and dates. It never opens or changes your actual files, so your data always stays safe.

### 2. How It Works (Step-by-Step)
1. **Check the Drives:** The program checks that each target drive or folder is really attached before it starts looking.
2. **Walk the Folders:** It walks through your folders and reads basic labels like file name, size, and last saved date.
3. **Spot Changes:** It creates a short fingerprint for each folder so it can **skip unchanged folders** on the next visit.
4. **Save the Catalog:** It saves those labels into a database (a neat digital filing cabinet) for fast lookups later.
5. **Answer Searches:** You ask for a file through the command line, a web page, or an API (a waiter that takes search requests and brings back answers).

### 3. Key Parts (The Building Blocks)
* **`cmd/roindex`** — Starts the program and reads your typed commands like `scan`, `search`, and `serve`.
* **`internal/walker`** — Walks through local and mounted folders to read file labels without opening file contents.
* **`internal/walker/ftp`** — Connects to phones or remote boxes over FTP (a simple way to list files over Wi-Fi) to read their file labels.
* **`internal/mount`** — Checks that a drive is really plugged in so a missing drive never erases your catalog.
* **`internal/scan`** — Runs the full walk, spots changes, and schedules repeat visits on a timer.
* **`internal/store`** — Saves and updates your file catalog in SQLite (a single local filing-cabinet file) or PostgreSQL (a shared filing-cabinet server).
* **`internal/search`** — Defines the simple rules for matching your search words against saved file names and paths.
* **`internal/search/sqlsearch`** — Runs those search rules inside the database to return matching files quickly.
* **`internal/api`** — Answers search requests over the network and checks your secret key before replying.
* **`internal/web`** — Serves an optional, tiny web search page you can open in a browser.
* **`deploy/`** — Holds sample settings and startup files for running roindex on a server.

### 4. Common Questions & Troubleshooting
* **A drive gets unplugged:** roindex notices the missing drive and refuses to erase that drive's saved files.
* **Too many files vanish at once:** If more than 30% of a big folder disappears, roindex pauses and waits for you to confirm with `--accept-deletes`.
* **Someone asks without a key:** The web API blocks the request until the caller sends a valid secret key.
