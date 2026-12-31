# Benchmarks

These real speed tests show how fast roindex catalogs files across very different drives and connections.

### 1. What This Does (TL;DR)
This page shows real stopwatch results from scanning a fast computer drive, a Windows drive, and a phone over Wi-Fi. It helps you guess how long your own first scan and repeat scans will take.

### 2. How It Works (Step-by-Step)
1. **Pick a Test Target:** We ran roindex against a local Linux folder, a mounted Windows NTFS drive, and an Android phone over Wi-Fi.
2. **Adjust Parallel Workers:** We changed `concurrency` (how many folders roindex reads at the same time) to match each drive's comfort level.
3. **Measure the First Walk:** We timed how long it took to read every file label and save it into SQLite (a single local filing-cabinet file).
4. **Repeat with No Changes:** We ran the Windows folder scan a second time to see how fast roindex **skips unchanged folders**.
5. **Check the Final File Size:** We measured the finished SQLite file size on disk, including its fast search indexes (the back-of-the-book index for instant lookup).

### 3. Key Parts (The Building Blocks)
* **Local `ext4` drive (repo, concurrency 4)** — Scanned **23 folders** and **42 files** in **4 ms** (**9,903 files/sec**).
* **Mounted NTFS drive `fuseblk` (`Python314`, concurrency 4)** — Scanned **550 folders** and **5,440 files** in **445 ms** (**12,225 files/sec**).
* **Mounted NTFS drive rescan with no changes** — Checked **550 folders** and **5,440 files** in **189 ms** (**28,851 files/sec**, **0 database writes**).
* **Mounted NTFS drive `fuseblk` (top 3 folder levels, concurrency 8)** — Scanned **30,566 folders** and **155,891 files** in **18.08 s** (**8,623 files/sec**, **38 skipped links**).
* **Android phone FTP over Wi-Fi (gentle single pass, concurrency 1, depth 2)** — Scanned **82 folders** and **3,155 files** in **9.70 s** (**325 files/sec**, **0 errors**).
* **Android phone FTP over Wi-Fi (earlier run, concurrency 2, depth 3)** — Scanned **116 folders** and **3,195 files** in **6.88 s** (**464 files/sec**, **0 errors**).
* **Combined SQLite index file size** — All those saved catalogs fit in **124 MB** (including fast search indexes).

Here is a quick side-by-side summary:

| Target | Folders | Files | Time | Speed | Notes |
|---|---:|---:|---:|---:|---|
| Local `ext4` repo (`concurrency 4`) | 23 | 42 | 4 ms | 9,903 files/sec | Local disk |
| NTFS `Python314` (`concurrency 4`) | 550 | 5,440 | 445 ms | 12,225 files/sec | First pass |
| NTFS `Python314` rescan (no changes) | 550 | 5,440 | 189 ms | 28,851 files/sec | 0 database writes |
| NTFS `fuseblk` (top 3 levels, `concurrency 8`) | 30,566 | 155,891 | 18.08 s | 8,623 files/sec | 38 skipped links |
| Android FTP (`concurrency 1`, depth 2) | 82 | 3,155 | 9.70 s | 325 files/sec | 0 errors |
| Android FTP (`concurrency 2`, depth 3) | 116 | 3,195 | 6.88 s | 464 files/sec | 0 errors |

### 4. Common Questions & Troubleshooting
* **Why were 38 links skipped on NTFS?** Some Windows folders contain shortcuts that point to places outside the drive. roindex skips them safely so it never gets stuck in a loop.
* **Why is a phone slower than a drive?** Wi-Fi and FTP (a simple way to list files over Wi-Fi) add a short wait for every folder. Using `concurrency 1` stays gentle on the phone battery and keeps **0 errors**.
* **Why is the rescan more than twice as fast?** When a folder's fingerprint stays the same, roindex performs **0 database writes** and moves straight to the next folder.
