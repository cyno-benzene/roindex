// Package web serves a minimal, dependency-free search UI backed by the
// existing authenticated HTTP API handler.
package web

import (
	"net/http"
)

// New returns an HTTP handler that serves the search UI at "/" and forwards
// "/api/v1/" requests to apiHandler (preserving Bearer token authentication).
func New(apiHandler http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(indexHTML))
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	})
	mux.Handle("/api/v1/", apiHandler)
	return mux
}

const indexHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>roindex — Search</title>
<style>
  :root {
    --bg: #f6f7f9; --surface: #fff; --border: #e2e5ea;
    --text: #1a1d21; --muted: #646b75; --accent: #2563eb;
    --accent-hover: #1d4ed8; --err-bg: #fef2f2; --err-text: #991b1b;
    --err-border: #fecaca; --row-hover: #f9fafb;
  }
  @media (prefers-color-scheme: dark) {
    :root {
      --bg: #0f1115; --surface: #171a21; --border: #282d37;
      --text: #e6e8ec; --muted: #939aa6; --accent: #3b82f6;
      --accent-hover: #60a5fa; --err-bg: #2a1416; --err-text: #fca5a5;
      --err-border: #5c2327; --row-hover: #1e222b;
    }
  }
  * { box-sizing: border-box; }
  body {
    margin: 0; font-family: system-ui, -apple-system, Segoe UI, Roboto, sans-serif;
    background: var(--bg); color: var(--text); line-height: 1.45;
  }
  .wrap { max-width: 1100px; margin: 0 auto; padding: 24px 16px 48px; }
  header {
    display: flex; flex-wrap: wrap; gap: 12px; align-items: center;
    justify-content: space-between; margin-bottom: 18px;
  }
  h1 { font-size: 1.25rem; margin: 0; font-weight: 650; letter-spacing: -0.01em; }
  .auth { display: flex; gap: 8px; align-items: center; }
  .auth input { width: 240px; }
  input, select, button {
    font: inherit; font-size: 0.9rem; border-radius: 6px;
    border: 1px solid var(--border); background: var(--surface); color: var(--text);
    padding: 7px 10px;
  }
  input:focus, select:focus { outline: 2px solid var(--accent); outline-offset: -1px; }
  button {
    cursor: pointer; background: var(--accent); color: #fff;
    border-color: transparent; font-weight: 500;
  }
  button:hover { background: var(--accent-hover); }
  button.secondary {
    background: var(--surface); color: var(--text); border-color: var(--border);
  }
  button.secondary:hover { background: var(--row-hover); }
  button:disabled { opacity: 0.5; cursor: not-allowed; }
  .card {
    background: var(--surface); border: 1px solid var(--border);
    border-radius: 10px; padding: 14px; margin-bottom: 14px;
  }
  .search-row { display: flex; gap: 8px; margin-bottom: 10px; }
  .search-row input[type="search"] { flex: 1; }
  .filters {
    display: flex; flex-wrap: wrap; gap: 8px; align-items: center;
    font-size: 0.85rem; color: var(--muted);
  }
  .filters label { display: inline-flex; align-items: center; gap: 5px; }
  .filters input[type="text"] { width: 120px; }
  .error {
    display: none; padding: 10px 12px; border-radius: 8px; margin-bottom: 14px;
    background: var(--err-bg); color: var(--err-text); border: 1px solid var(--err-border);
    font-size: 0.9rem;
  }
  .meta {
    display: flex; justify-content: space-between; align-items: center;
    font-size: 0.85rem; color: var(--muted); margin-bottom: 8px;
  }
  table { width: 100%; border-collapse: collapse; font-size: 0.9rem; }
  th, td { text-align: left; padding: 9px 10px; border-bottom: 1px solid var(--border); vertical-align: top; }
  th { font-weight: 600; font-size: 0.8rem; color: var(--muted); text-transform: uppercase; letter-spacing: 0.03em; }
  tr:hover td { background: var(--row-hover); }
  tr:last-child td { border-bottom: none; }
  .name { font-weight: 500; word-break: break-word; }
  .path { font-size: 0.8rem; color: var(--muted); word-break: break-all; margin-top: 2px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
  .badge {
    display: inline-block; font-size: 0.72rem; padding: 1px 6px; border-radius: 999px;
    border: 1px solid var(--border); color: var(--muted); margin-left: 6px;
  }
  .nowrap { white-space: nowrap; }
  .empty { text-align: center; padding: 32px 12px; color: var(--muted); font-size: 0.92rem; }
  .pager { display: flex; justify-content: center; margin-top: 12px; }
  .copy { font-size: 0.75rem; padding: 2px 7px; margin-left: 6px; }
</style>
</head>
<body>
<div class="wrap">
  <header>
    <h1>roindex</h1>
    <div class="auth">
      <input id="token" type="password" placeholder="API key (roi_...)" autocomplete="off">
      <button id="saveToken" class="secondary" type="button">Connect</button>
    </div>
  </header>

  <form id="form" class="card">
    <div class="search-row">
      <input id="q" type="search" placeholder="Search file names and paths…" autofocus>
      <button id="go" type="submit">Search</button>
    </div>
    <div class="filters">
      <label>Scope
        <select id="scope">
          <option value="name" selected>Filename only</option>
          <option value="path">Path only</option>
          <option value="both">Name + Path</option>
        </select>
      </label>
      <label>Root
        <select id="root"><option value="">All</option></select>
      </label>
      <label>Type
        <select id="type">
          <option value="">Any</option>
          <option>document</option><option>spreadsheet</option><option>presentation</option>
          <option>image</option><option>video</option><option>audio</option>
          <option>archive</option><option>code</option><option>email</option><option>log</option>
        </select>
      </label>
      <label>Ext
        <input id="ext" type="text" placeholder="pdf,xlsx">
      </label>
      <label>Sort
        <select id="sort">
          <option value="name">Name (A–Z)</option>
          <option value="-name">Name (Z–A)</option>
          <option value="-mtime">Newest</option>
          <option value="mtime">Oldest</option>
          <option value="-size">Largest</option>
          <option value="size">Smallest</option>
        </select>
      </label>
      <label><input id="deleted" type="checkbox"> Include deleted</label>
    </div>
  </form>

  <div id="err" class="error"></div>

  <div class="card">
    <div class="meta">
      <span id="summary">Enter your API key and search.</span>
      <span id="rootInfo"></span>
    </div>
    <table>
      <thead>
        <tr><th>File</th><th>Root</th><th class="nowrap">Size</th><th class="nowrap">Modified</th></tr>
      </thead>
      <tbody id="rows">
        <tr><td colspan="4" class="empty">No results yet.</td></tr>
      </tbody>
    </table>
    <div class="pager">
      <button id="more" class="secondary" type="button" hidden>Load more</button>
    </div>
  </div>
</div>

<script>
(() => {
  const $ = id => document.getElementById(id);
  const storeKey = 'roindex_api_token';
  let cursor = '';
  let shown = 0;

  const saved = sessionStorage.getItem(storeKey) || '';
  if (saved) $('token').value = saved;

  function showErr(msg) {
    const el = $('err');
    el.textContent = msg || '';
    el.style.display = msg ? 'block' : 'none';
  }

  function fmtSize(bytes) {
    if (bytes === 0) return '0 B';
    const units = ['B','KB','MB','GB','TB'];
    const i = Math.min(units.length - 1, Math.floor(Math.log(bytes) / Math.log(1024)));
    return (bytes / Math.pow(1024, i)).toFixed(i === 0 ? 0 : 1) + ' ' + units[i];
  }

  function fmtTime(iso) {
    if (!iso) return '';
    const d = new Date(iso);
    return isNaN(d) ? iso : d.toISOString().slice(0, 16).replace('T', ' ');
  }

  async function api(path) {
    const tok = $('token').value.trim();
    if (!tok) throw new Error('Enter an API key (roi_...) first.');
    const res = await fetch(path, { headers: { Authorization: 'Bearer ' + tok } });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
    return data;
  }

  async function loadRoots() {
    const data = await api('/api/v1/roots');
    const sel = $('root');
    const prev = sel.value;
    sel.innerHTML = '<option value="">All</option>';
    let totalFiles = 0;
    for (const r of (data.roots || [])) {
      totalFiles += r.live_files || 0;
      const opt = document.createElement('option');
      opt.value = r.name;
      opt.textContent = r.name + ' (' + (r.live_files || 0).toLocaleString() + ')';
      sel.appendChild(opt);
    }
    if (prev) sel.value = prev;
    $('rootInfo').textContent = (data.roots || []).length + ' root(s), ' + totalFiles.toLocaleString() + ' files indexed';
  }

  function renderRows(files, append) {
    const tbody = $('rows');
    if (!append) tbody.innerHTML = '';
    if (!append && files.length === 0) {
      tbody.innerHTML = '<tr><td colspan="4" class="empty">No matching files.</td></tr>';
      return;
    }
    for (const f of files) {
      const tr = document.createElement('tr');
      const tdFile = document.createElement('td');
      const nameDiv = document.createElement('div');
      nameDiv.className = 'name';
      nameDiv.textContent = f.name;
      if (f.deleted) {
        const b = document.createElement('span');
        b.className = 'badge';
        b.textContent = 'deleted';
        nameDiv.appendChild(b);
      }
      const copyBtn = document.createElement('button');
      copyBtn.type = 'button';
      copyBtn.className = 'secondary copy';
      copyBtn.textContent = 'Copy path';
      copyBtn.onclick = async () => {
        try {
          await navigator.clipboard.writeText(f.full_path);
          copyBtn.textContent = 'Copied';
          setTimeout(() => copyBtn.textContent = 'Copy path', 1200);
        } catch {
          copyBtn.textContent = 'Failed';
        }
      };
      nameDiv.appendChild(copyBtn);
      const pathDiv = document.createElement('div');
      pathDiv.className = 'path';
      pathDiv.textContent = f.full_path;
      tdFile.appendChild(nameDiv);
      tdFile.appendChild(pathDiv);

      const tdRoot = document.createElement('td');
      tdRoot.className = 'nowrap';
      tdRoot.textContent = f.root;

      const tdSize = document.createElement('td');
      tdSize.className = 'nowrap';
      tdSize.textContent = fmtSize(f.size);

      const tdMod = document.createElement('td');
      tdMod.className = 'nowrap';
      tdMod.textContent = fmtTime(f.modified_at);

      tr.append(tdFile, tdRoot, tdSize, tdMod);
      tbody.appendChild(tr);
    }
  }

  async function runSearch(append) {
    showErr('');
    const p = new URLSearchParams();
    const q = $('q').value.trim();
    if (q) p.set('q', q);
    p.set('scope', $('scope').value || 'name');
    if ($('root').value) p.set('root', $('root').value);
    if ($('type').value) p.set('type', $('type').value);
    if ($('ext').value.trim()) p.set('ext', $('ext').value.trim());
    if ($('sort').value) p.set('sort', $('sort').value);
    if ($('deleted').checked) p.set('include_deleted', '1');
    p.set('limit', '50');
    p.set('count', '1');
    if (append && cursor) p.set('cursor', cursor);

    try {
      const data = await api('/api/v1/search?' + p.toString());
      const files = data.files || [];
      renderRows(files, append);
      shown = append ? shown + files.length : files.length;
      cursor = data.next_cursor || '';
      const total = typeof data.total === 'number' ? ' of ' + data.total.toLocaleString() : '';
      $('summary').textContent = 'Showing ' + shown.toLocaleString() + total + ' result(s)';
      $('more').hidden = !cursor;
    } catch (e) {
      showErr(e.message);
    }
  }

  $('saveToken').addEventListener('click', async () => {
    showErr('');
    const tok = $('token').value.trim();
    if (!tok) { sessionStorage.removeItem(storeKey); showErr('API key cleared.'); return; }
    sessionStorage.setItem(storeKey, tok);
    try {
      await loadRoots();
      await runSearch(false);
    } catch (e) {
      showErr(e.message);
    }
  });
  $('form').addEventListener('submit', e => {
    e.preventDefault();
    const tok = $('token').value.trim();
    if (tok) sessionStorage.setItem(storeKey, tok);
    runSearch(false);
  });
  $('more').addEventListener('click', () => runSearch(true));

  if (saved) {
    loadRoots().then(() => runSearch(false)).catch(e => showErr(e.message));
  }
})();
</script>
</body>
</html>
`
