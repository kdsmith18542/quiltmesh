package requests

import (
	"io"
	"net/http"
)

// maintainerConsoleCSP keeps the maintainer console self-contained and
// same-origin only; admin bearer tokens are entered into page memory and
// never persisted by the console.
const maintainerConsoleCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func writeConsoleAsset(w http.ResponseWriter, contentType, body string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", maintainerConsoleCSP)
	w.Header().Set("X-Frame-Options", "DENY")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

func (s *Server) handleConsoleHTML(w http.ResponseWriter, r *http.Request) {
	writeConsoleAsset(w, "text/html; charset=utf-8", maintainerConsoleHTML)
}

func (s *Server) handleConsoleJS(w http.ResponseWriter, r *http.Request) {
	writeConsoleAsset(w, "text/javascript; charset=utf-8", maintainerConsoleJS)
}

func (s *Server) handleConsoleCSS(w http.ResponseWriter, r *http.Request) {
	writeConsoleAsset(w, "text/css; charset=utf-8", maintainerConsoleCSS)
}

const maintainerConsoleHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Quiltmesh request board console</title>
  <link rel="stylesheet" href="/admin/console.css">
  <script src="/admin/console.js" defer></script>
</head>
<body>
  <header>
    <h1>Quiltmesh request board console</h1>
    <p>Maintainer-only review for the metadata-only request board. The admin token stays in this page's memory only and is never stored by the console. Reviews never publish or sign manifests automatically.</p>
  </header>

  <form id="auth-form" class="card">
    <label for="admin-token">Admin token</label>
    <input id="admin-token" name="admin-token" type="password" autocomplete="off" spellcheck="false" required>
    <button type="submit">Unlock console</button>
  </form>
  <p id="status" role="status" aria-live="polite"></p>

  <main>
    <section class="card">
      <div class="section-head">
        <h2>Abuse reports</h2>
        <button id="refresh-reports" type="button">Refresh reports</button>
      </div>
      <div id="reports" aria-live="polite"></div>
    </section>

    <section class="card">
      <div class="section-head">
        <h2>Requests</h2>
        <button id="refresh-requests" type="button">Refresh requests</button>
      </div>
      <div id="requests" aria-live="polite"></div>
    </section>

    <section class="card">
      <h2>Review request</h2>
      <form id="review-form">
        <label for="review-id">Request ID</label>
        <input id="review-id" type="text" readonly placeholder="Select a request above">
        <label for="review-status">Status</label>
        <select id="review-status">
          <option value="open">Open</option>
          <option value="under_review">Under review</option>
          <option value="accepted">Accepted</option>
          <option value="declined">Declined</option>
          <option value="duplicate">Duplicate</option>
          <option value="blocked">Blocked</option>
          <option value="tombstoned">Tombstoned</option>
          <option value="withdrawn">Withdrawn</option>
        </select>
        <label for="review-note">Public reviewer note</label>
        <textarea id="review-note" rows="2" maxlength="1000"></textarea>
        <label for="review-duplicate">Duplicate of request ID (optional)</label>
        <input id="review-duplicate" type="text" maxlength="64">
        <label for="review-manifests">Linked accepted manifests (one per line: man:&lt;64 hex&gt;[, variant, ...])</label>
        <textarea id="review-manifests" rows="3" spellcheck="false"></textarea>
        <button type="submit">Save review</button>
      </form>
    </section>

    <section class="card">
      <h2>Tombstone linked manifest</h2>
      <p>Marks accepted requests linked to this signed manifest digest as tombstoned. Signed catalogue/tombstone publication remains a separate operator step.</p>
      <form id="tombstone-form">
        <label for="tombstone-manifest">Manifest digest</label>
        <input id="tombstone-manifest" type="text" placeholder="man:&lt;64 hex&gt;" spellcheck="false" required>
        <label for="tombstone-note">Note</label>
        <input id="tombstone-note" type="text" maxlength="1000">
        <button type="submit">Mark linked requests tombstoned</button>
      </form>
    </section>
  </main>
</body>
</html>
`

const maintainerConsoleCSS = `:root { color-scheme: light dark; font-family: system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; }
* { box-sizing: border-box; }
body { margin: 0; padding: 1.5rem; max-width: 1100px; margin-inline: auto; line-height: 1.45; }
header h1 { margin: 0 0 0.35rem; font-size: 1.5rem; }
header p { margin: 0 0 1rem; opacity: 0.8; }
.card { border: 1px solid #8884; border-radius: 10px; padding: 1rem; margin: 0 0 1rem; }
.section-head { display: flex; align-items: center; justify-content: space-between; gap: 1rem; }
h2 { margin: 0 0 0.75rem; font-size: 1.05rem; }
form { display: grid; gap: 0.45rem; }
label { font-size: 0.85rem; font-weight: 600; }
input, select, textarea, button { font: inherit; padding: 0.45rem 0.55rem; border-radius: 7px; border: 1px solid #8886; background: transparent; color: inherit; }
button { cursor: pointer; justify-self: start; padding-inline: 0.85rem; }
button:disabled { opacity: 0.55; cursor: not-allowed; }
#status { min-height: 1.4em; font-size: 0.9rem; }
#status.is-error { color: #c62828; }
.item { border-top: 1px solid #8883; padding: 0.65rem 0; }
.item:first-child { border-top: 0; padding-top: 0; }
.item h3 { margin: 0 0 0.25rem; font-size: 0.98rem; }
.meta { font-size: 0.82rem; opacity: 0.8; margin: 0 0 0.35rem; }
.note { white-space: pre-wrap; margin: 0.25rem 0; }
.row { display: flex; gap: 0.5rem; align-items: center; flex-wrap: wrap; }
`

const maintainerConsoleJS = `(function () {
  'use strict';

  var adminToken = '';
  var selectedId = '';
  var statusNode = document.getElementById('status');
  var reportsNode = document.getElementById('reports');
  var requestsNode = document.getElementById('requests');
  var authForm = document.getElementById('auth-form');
  var tokenInput = document.getElementById('admin-token');
  var reviewForm = document.getElementById('review-form');
  var tombstoneForm = document.getElementById('tombstone-form');

  function setStatus(message, isError) {
    statusNode.textContent = message;
    statusNode.className = isError ? 'is-error' : '';
  }

  function clearNode(node) {
    while (node.firstChild) node.removeChild(node.firstChild);
  }

  function el(tag, text) {
    var node = document.createElement(tag);
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function relativeTime(value) {
    if (!value) return '';
    var date = new Date(value);
    if (isNaN(date.getTime())) return String(value);
    return date.toLocaleString();
  }

  function api(method, path, body) {
    if (!adminToken) return Promise.reject(new Error('Enter the admin token first.'));
    var headers = { Authorization: 'Bearer ' + adminToken };
    var init = { method: method, headers: headers, cache: 'no-store' };
    if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
      init.body = JSON.stringify(body);
    }
    return fetch(path, init).then(function (response) {
      return response.json().catch(function () { return {}; }).then(function (data) {
        if (!response.ok) throw new Error(data.error || 'HTTP ' + response.status);
        return data;
      });
    });
  }

  function renderReports(reports) {
    clearNode(reportsNode);
    if (!reports.length) {
      reportsNode.appendChild(el('p', 'No open reports.'));
      return;
    }
    reports.forEach(function (report) {
      var item = el('article', undefined);
      item.className = 'item';
      var heading = report.id + ' · ';
      if (report.requestId) heading += 'request ' + report.requestId;
      else heading += 'answer · ' + (report.model || 'unknown model');
      item.appendChild(el('h3', heading));
      var meta = el('p', 'Reason: ' + report.reason + ' · ' + relativeTime(report.createdAt));
      meta.className = 'meta';
      item.appendChild(meta);
      if (report.note) {
        var note = el('p', report.note);
        note.className = 'note';
        item.appendChild(note);
      }
      if (report.contact) item.appendChild(el('p', 'Contact: ' + report.contact));
      if (report.requestId) {
        var row = el('div', undefined);
        row.className = 'row';
        var open = el('button', 'Open request review');
        open.type = 'button';
        open.addEventListener('click', function () {
          document.getElementById('review-id').value = report.requestId;
          selectedId = report.requestId;
          setStatus('Selected request ' + report.requestId + '. Refresh requests and choose Review to edit it.', false);
        });
        row.appendChild(open);
        item.appendChild(row);
      }
      reportsNode.appendChild(item);
    });
  }

  function renderRequests(items) {
    clearNode(requestsNode);
    if (!items.length) {
      requestsNode.appendChild(el('p', 'No requests match.'));
      return;
    }
    items.forEach(function (req) {
      var item = el('article', undefined);
      item.className = 'item';
      item.appendChild(el('h3', req.modelName + ' · ' + req.id));
      item.appendChild(el('p', 'Status: ' + req.status + ' · votes: ' + req.votes + ' · updated ' + relativeTime(req.updatedAt)));
      if (req.license && req.license.spdx) item.appendChild(el('p', 'License: ' + req.license.spdx));
      if (req.notes) {
        var notes = el('p', req.notes);
        notes.className = 'note';
        item.appendChild(notes);
      }
      if (req.statusNote) item.appendChild(el('p', 'Reviewer note: ' + req.statusNote));
      var row = el('div', undefined);
      row.className = 'row';
      var button = el('button', 'Review');
      button.type = 'button';
      button.addEventListener('click', function () {
        selectedId = req.id;
        document.getElementById('review-id').value = req.id;
        document.getElementById('review-status').value = req.status;
        document.getElementById('review-note').value = req.statusNote || '';
        document.getElementById('review-duplicate').value = req.duplicateOf || '';
        var lines = [];
        (req.manifests || []).forEach(function (m) {
          var line = m.manifest;
          if (m.variants && m.variants.length) line += ', ' + m.variants.join(', ');
          lines.push(line);
        });
        document.getElementById('review-manifests').value = lines.join('\n');
        setStatus('Editing request ' + req.id + '.', false);
      });
      row.appendChild(button);
      item.appendChild(row);
      requestsNode.appendChild(item);
    });
  }

  function parseManifestLines(raw) {
    var refs = [];
    raw.split('\n').forEach(function (line) {
      line = line.trim();
      if (!line) return;
      var parts = line.split(',');
      var manifest = parts[0].trim();
      if (!/^man:[0-9a-f]{64}$/.test(manifest)) {
        throw new Error('Invalid manifest digest in linked manifests.');
      }
      var variants = parts.slice(1).map(function (v) { return v.trim(); }).filter(function (v) { return v.length > 0; });
      var ref = { manifest: manifest };
      if (variants.length) ref.variants = variants;
      refs.push(ref);
    });
    return refs;
  }

  function loadReports() {
    return api('GET', '/v0/admin/reports').then(function (data) {
      renderReports(data.reports || []);
    });
  }

  function loadRequests() {
    return api('GET', '/v0/requests?limit=100&sort=recent').then(function (data) {
      renderRequests(data.requests || []);
    });
  }

  function refreshBoth() {
    setStatus('Loading request board data…', false);
    return Promise.all([loadReports(), loadRequests()]).then(function () {
      setStatus('Loaded reports and requests.', false);
    }).catch(function (err) {
      setStatus(err.message || 'Request failed.', true);
    });
  }

  authForm.addEventListener('submit', function (event) {
    event.preventDefault();
    adminToken = tokenInput.value;
    tokenInput.value = '';
    if (!adminToken) {
      setStatus('Enter the admin token first.', true);
      return;
    }
    refreshBoth();
  });

  document.getElementById('refresh-reports').addEventListener('click', function () {
    loadReports().then(function () { setStatus('Reports refreshed.', false); }).catch(function (err) {
      setStatus(err.message || 'Could not load reports.', true);
    });
  });

  document.getElementById('refresh-requests').addEventListener('click', function () {
    loadRequests().then(function () { setStatus('Requests refreshed.', false); }).catch(function (err) {
      setStatus(err.message || 'Could not load requests.', true);
    });
  });

  reviewForm.addEventListener('submit', function (event) {
    event.preventDefault();
    var id = document.getElementById('review-id').value.trim();
    if (!id) {
      setStatus('Select a request to review first.', true);
      return;
    }
    var body = {};
    var statusValue = document.getElementById('review-status').value;
    if (statusValue) body.status = statusValue;
    var note = document.getElementById('review-note').value;
    if (note.trim() !== '') body.statusNote = note.trim();
    var duplicate = document.getElementById('review-duplicate').value.trim();
    if (duplicate !== '') body.duplicateOf = duplicate;
    var manifestsRaw = document.getElementById('review-manifests').value.trim();
    if (manifestsRaw !== '') {
      try {
        body.manifests = parseManifestLines(manifestsRaw);
      } catch (err) {
        setStatus(err.message, true);
        return;
      }
    }
    if (!Object.keys(body).length) {
      setStatus('No review fields to save.', true);
      return;
    }
    api('PATCH', '/v0/requests/' + encodeURIComponent(id), body).then(function (updated) {
      setStatus('Saved review for ' + updated.id + ' (' + updated.status + ').', false);
      return loadRequests();
    }).catch(function (err) {
      setStatus(err.message || 'Could not save review.', true);
    });
  });

  tombstoneForm.addEventListener('submit', function (event) {
    event.preventDefault();
    var manifest = document.getElementById('tombstone-manifest').value.trim();
    var note = document.getElementById('tombstone-note').value.trim();
    var body = { manifest: manifest };
    if (note) body.note = note;
    api('POST', '/v0/admin/tombstone', body).then(function (data) {
      var count = (data.requests || []).length;
      setStatus('Marked ' + count + ' linked request(s) tombstoned.', false);
      return loadRequests();
    }).catch(function (err) {
      setStatus(err.message || 'Could not tombstone manifest.', true);
    });
  });

  setStatus('Enter the admin token to load maintainer data.', false);
})();
`
