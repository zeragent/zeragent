package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// WebUI：一个页面 + 两个 JSON 接口，看状态目录里的会话（上下文布局 + 账本）。
// 不建模板引擎、不引前端构建：一整块 HTML 字符串 + 原生 fetch。

func (s *Server) stateDir() string {
	if s.cfg.StateDir != "" {
		return s.cfg.StateDir
	}
	return "state"
}

func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("content-type", "text/html; charset=utf-8")
	w.Write([]byte(uiHTML))
}

type sessionRow struct {
	SID     string `json:"sid"`
	Turns   int    `json:"turns"`
	Items   int    `json:"items"`
	Keep    int    `json:"keep"`
	Note    string `json:"note"`
	Pins    int    `json:"pins"`
	Usage   Usage  `json:"usage"`
	Updated string `json:"updated"`
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	entries, _ := os.ReadDir(s.stateDir())
	rows := []sessionRow{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.stateDir(), e.Name()))
		if err != nil {
			continue
		}
		var st State
		if json.Unmarshal(raw, &st) != nil {
			continue
		}
		info, _ := e.Info()
		row := sessionRow{
			SID: st.SID, Turns: countTurns(st.Items), Items: len(st.Items), Keep: st.Keep,
			Note: st.Note, Pins: len(st.Pins), Usage: st.Usage,
		}
		if info != nil {
			row.Updated = info.ModTime().Format("2006-01-02 15:04:05")
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Updated > rows[j].Updated })
	writeJSON(w, rows)
}

func (s *Server) handleSessionDetail(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	if sid == "" || strings.ContainsAny(sid, `/\`) || strings.Contains(sid, "..") {
		http.Error(w, "bad sid", http.StatusBadRequest)
		return
	}
	raw, err := os.ReadFile(filepath.Join(s.stateDir(), sid+".json"))
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		http.Error(w, "bad state", http.StatusInternalServerError)
		return
	}
	writeJSON(w, st)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("content-type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

const uiHTML = `<!doctype html>
<html lang="zh">
<meta charset="utf-8">
<title>zeragent</title>
<style>
  :root { color-scheme: light dark; }
  body { font: 14px/1.5 ui-sans-serif, system-ui, sans-serif; margin: 0; padding: 24px; max-width: 1100px; }
  h1 { font-size: 18px; margin: 0 0 16px; }
  table { border-collapse: collapse; width: 100%; }
  th, td { text-align: left; padding: 6px 10px; border-bottom: 1px solid #8884; vertical-align: top; }
  th { font-weight: 600; font-size: 12px; text-transform: uppercase; opacity: .7; }
  tr.row { cursor: pointer; }
  tr.row:hover { background: #8881; }
  .muted { opacity: .6; }
  .mono { font-family: ui-monospace, monospace; font-size: 12px; }
  pre { white-space: pre-wrap; word-break: break-word; margin: 4px 0 0; }
  #detail { margin-top: 24px; }
  .item { border: 1px solid #8884; border-radius: 6px; padding: 8px 12px; margin: 8px 0; }
  .item .head { font-size: 12px; opacity: .7; margin-bottom: 4px; }
  .note { border-left: 3px solid #4a8; padding-left: 10px; }
  .bar { display: inline-block; height: 8px; background: #4a8; vertical-align: middle; margin-right: 6px; }
</style>
<h1>zeragent</h1>
<div id="sessions">loading…</div>
<div id="detail"></div>

<script>
const esc = (s) => String(s ?? '').replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]));
const fmt = (n) => (n || 0).toLocaleString('en-US');

async function loadSessions() {
  const rows = await (await fetch('/api/sessions')).json();
  const el = document.getElementById('sessions');
  if (!rows.length) { el.textContent = 'no sessions yet'; return; }
  el.innerHTML = '<table><thead><tr>' +
    ['sid', 'turns', 'keep', 'items', 'usage (in / cached / out)', 'note', 'updated'].map((h) => '<th>' + h + '</th>').join('') +
    '</tr></thead><tbody>' + rows.map((r) => '<tr class="row" data-sid="' + esc(r.sid) + '">' +
      '<td class="mono">' + esc(r.sid) + '</td>' +
      '<td>' + r.turns + '</td>' +
      '<td>' + r.keep + '</td>' +
      '<td>' + r.items + '</td>' +
      '<td>' + fmt(r.usage.input) + ' / ' + fmt(r.usage.cached) + ' / ' + fmt(r.usage.output) + '</td>' +
      '<td>' + esc((r.note || '').slice(0, 60)) + '</td>' +
      '<td class="muted">' + esc(r.updated) + '</td></tr>').join('') + '</tbody></table>';
  for (const tr of el.querySelectorAll('tr.row')) {
    tr.onclick = () => loadSession(tr.dataset.sid);
  }
}

async function loadSession(sid) {
  const st = await (await fetch('/api/sessions/' + encodeURIComponent(sid))).json();
  const el = document.getElementById('detail');
  const u = st.usage || {};
  let html = '<h1 class="mono">' + esc(st.sid) + '</h1>';
  html += '<p class="muted">keep ' + st.keep + ' turns &middot; usage total: ' + fmt(u.input) + ' in (' +
    fmt(u.cached) + ' cached), ' + fmt(u.output) + ' out</p>';
  if (st.note) html += '<div class="note"><b>work state</b><pre>' + esc(st.note) + '</pre></div>';
  if (st.pins && st.pins.length) {
    html += '<div class="note"><b>pinned</b><ul>' + st.pins.map((p) => '<li>' + esc(p) + '</li>').join('') + '</ul></div>';
  }
  html += '<h1>context layout</h1>';
  (st.items || []).forEach((it) => {
    const who = it.type === 'message' ? it.role : it.type;
    const body = it.type === 'message' ? (it.content || []).map((p) => p.text).join('')
      : it.type === 'function_call' ? it.name + '( ' + it.arguments + ' )'
      : it.output || '';
    html += '<div class="item"><div class="head">' + esc(who) + (it.call_id ? ' &middot; ' + esc(it.call_id) : '') +
      '</div><pre>' + esc(body) + '</pre></div>';
  });
  el.innerHTML = html;
  el.scrollIntoView({ behavior: 'smooth', block: 'start' });
}

loadSessions();
</script>
</html>`
