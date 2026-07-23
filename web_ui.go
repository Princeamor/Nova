package main

import (
    "log"
    "net/http"
    "strings"
    "sync"
    "time"

    "github.com/gorilla/websocket"
)

type WebMessage struct {
    Type    string `json:"type"`
    Speaker string `json:"speaker"`
    Text    string `json:"text"`
    Time    string `json:"time"`
}

type WebHub struct {
    mu          sync.Mutex
    clients     map[*websocket.Conn]bool
    history     []WebMessage
    sendToAgent func(speaker, text string)
}

func NewWebHub(sendToAgent func(speaker, text string)) *WebHub {
    return &WebHub{
        clients:     make(map[*websocket.Conn]bool),
        history:     make([]WebMessage, 0, 200),
        sendToAgent: sendToAgent,
    }
}

func (h *WebHub) Broadcast(msg WebMessage) {
    if strings.TrimSpace(msg.Time) == "" {
        msg.Time = time.Now().Format(time.RFC3339)
    }
    h.mu.Lock()
    h.history = append(h.history, msg)
    if len(h.history) > 200 {
        h.history = h.history[len(h.history)-200:]
    }
    clients := make([]*websocket.Conn, 0, len(h.clients))
    for c := range h.clients {
        clients = append(clients, c)
    }
    h.mu.Unlock()
    for _, c := range clients {
        if err := c.WriteJSON(msg); err != nil {
            h.removeClient(c)
            _ = c.Close()
        }
    }
}

func (h *WebHub) addClient(c *websocket.Conn) {
    h.mu.Lock()
    h.clients[c] = true
    history := append([]WebMessage(nil), h.history...)
    h.mu.Unlock()
    for _, msg := range history {
        _ = c.WriteJSON(msg)
    }
}

func (h *WebHub) removeClient(c *websocket.Conn) {
    h.mu.Lock()
    delete(h.clients, c)
    h.mu.Unlock()
}

func (h *WebHub) handleWS(w http.ResponseWriter, r *http.Request) {
    upgrader := websocket.Upgrader{
        CheckOrigin: func(r *http.Request) bool {
            return true
        },
    }
    conn, err := upgrader.Upgrade(w, r, nil)
    if err != nil {
        log.Printf("websocket upgrade failed: %v", err)
        return
    }
    defer conn.Close()
    h.addClient(conn)
    defer h.removeClient(conn)
    for {
        var msg WebMessage
        if err := conn.ReadJSON(&msg); err != nil {
            return
        }
        msg.Text = strings.TrimSpace(msg.Text)
        if msg.Text == "" {
            continue
        }
        if strings.TrimSpace(msg.Speaker) == "" {
            msg.Speaker = "Web"
        }
        if strings.TrimSpace(msg.Type) == "" {
            msg.Type = "user_message"
        }
        msg.Time = time.Now().Format(time.RFC3339)
        h.Broadcast(msg)
        if msg.Type == "user_message" && h.sendToAgent != nil {
            h.sendToAgent(msg.Speaker, msg.Text)
        }
    }
}

func (h *WebHub) handleIndex(w http.ResponseWriter, r *http.Request) {
    w.Header().Set("Content-Type", "text/html; charset=utf-8")
    _, _ = w.Write([]byte(novaWebHTML))
}

func (b *Bridge) startWebUI() {
    listen := strings.TrimSpace(b.cfg.Web.Listen)
    if listen == "" {
        // Changed default port from :8080 to :6010
        listen = ":6010"
    }
    b.hub = NewWebHub(func(speaker, text string) {
        if b.el == nil {
            return
        }
        // Send typed web text into the same ElevenLabs conversation.
        // Prefixing the speaker preserves multi-user context for Nova.
        b.el.sendUserMessage(speaker + ": " + text)
    })
    mux := http.NewServeMux()
    mux.HandleFunc("/", b.hub.handleIndex)
    mux.HandleFunc("/ws", b.hub.handleWS)
    // Also serve under the /nova/ prefix so a path-preserving reverse proxy
    // (e.g. maze.bz/nova/ -> this backend, no URL rewrite) reaches the same
    // handlers. The page JS connects to /nova/ws.
    mux.HandleFunc("/nova/", b.hub.handleIndex)
    mux.HandleFunc("/nova/ws", b.hub.handleWS)

    cert := strings.TrimSpace(b.cfg.Web.TLSCert)
    key := strings.TrimSpace(b.cfg.Web.TLSKey)
    if cert != "" && key != "" {
        // Serve https/wss directly so the page and its WebSocket share one
        // secure origin (no reverse proxy needed).
        log.Printf("Nova web UI listening on %s (https/wss)", listen)
        if err := http.ListenAndServeTLS(listen, cert, key, mux); err != nil {
            log.Printf("Nova web UI stopped: %v", err)
        }
        return
    }

    log.Printf("Nova web UI listening on %s (http/ws)", listen)
    if err := http.ListenAndServe(listen, mux); err != nil {
        log.Printf("Nova web UI stopped: %v", err)
    }
}

const novaWebHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width, initial-scale=1" />
<title>Nova Bridge</title>
<style>
:root {
  color-scheme: dark;
  --bg: #0b1020;
  --panel: #121a33;
  --panel2: #182244;
  --text: #eef3ff;
  --muted: #95a3c6;
  --nova: #75e0ff;
  --user: #a6ffbf;
  --border: #2a3866;
}
* { box-sizing: border-box; }
body {
  margin: 0;
  font-family: system-ui, -apple-system, Segoe UI, Roboto, Arial, sans-serif;
  background: radial-gradient(circle at top, #17244a 0, var(--bg) 45%);
  color: var(--text);
  height: 100vh;
  display: flex;
  justify-content: center;
  align-items: stretch;
}
.app {
  width: min(100%, 980px);
  display: flex;
  flex-direction: column;
  padding: 18px;
  gap: 12px;
}
.header {
  background: rgba(18, 26, 51, 0.92);
  border: 1px solid var(--border);
  border-radius: 18px;
  padding: 14px 16px;
  box-shadow: 0 14px 40px rgba(0,0,0,.28);
}
.header h1 { margin: 0; font-size: 22px; }
.header .sub { color: var(--muted); margin-top: 4px; font-size: 14px; }
.status { float: right; font-size: 13px; color: var(--muted); }
.log {
  flex: 1;
  overflow-y: auto;
  background: rgba(18, 26, 51, 0.78);
  border: 1px solid var(--border);
  border-radius: 18px;
  padding: 14px;
  box-shadow: inset 0 0 40px rgba(0,0,0,.18);
}
.msg {
  background: rgba(255,255,255,.045);
  border: 1px solid rgba(255,255,255,.075);
  border-radius: 14px;
  padding: 10px 12px;
  margin: 8px 0;
  line-height: 1.42;
}
.msg .meta { font-size: 12px; color: var(--muted); margin-bottom: 4px; }
.msg.nova .speaker { color: var(--nova); font-weight: 700; }
.msg.user .speaker { color: var(--user); font-weight: 700; }
.msg.system .speaker { color: #ffd479; font-weight: 700; }
.composer {
  display: grid;
  grid-template-columns: 170px 1fr 110px;
  gap: 8px;
  background: rgba(18, 26, 51, 0.92);
  border: 1px solid var(--border);
  border-radius: 18px;
  padding: 10px;
}
input, button {
  border: 1px solid var(--border);
  border-radius: 12px;
  background: var(--panel2);
  color: var(--text);
  padding: 12px;
  font-size: 15px;
}
button {
  cursor: pointer;
  background: linear-gradient(135deg, #4b7dff, #7e5cff);
  border: none;
  font-weight: 700;
}
button:disabled { opacity: .45; cursor: not-allowed; }
.text { white-space: pre-wrap; }
.codewrap {
  position: relative;
  margin: 8px 0;
}
.codewrap pre {
  background: #0a1330;
  border: 1px solid var(--border);
  border-radius: 10px;
  padding: 12px;
  overflow-x: auto;
  margin: 0;
  font-family: Consolas, "Courier New", monospace;
  font-size: 13px;
  line-height: 1.4;
}
.copybtn {
  position: absolute;
  top: 6px;
  right: 6px;
  padding: 4px 10px;
  font-size: 12px;
  font-weight: 700;
  border: none;
  border-radius: 8px;
  cursor: pointer;
  background: linear-gradient(135deg, #4b7dff, #7e5cff);
  color: #fff;
}
@media (max-width: 720px) {
  .composer { grid-template-columns: 1fr; }
  .status { float: none; display: block; margin-top: 6px; }
}
</style>
</head>
<body>
<div class="app">
  <div class="header">
    <span id="status" class="status">connecting...</span>
    <h1>Nova Bridge</h1>
    <div class="sub">Live ElevenLabs transcript + typed replies into the same Nova conversation.</div>
  </div>
  <div id="log" class="log"></div>
  <form id="form" class="composer">
    <input id="speaker" autocomplete="name" placeholder="Your name" value="Web" />
    <input id="text" autocomplete="off" placeholder="Type to Nova..." />
    <button id="send" type="submit">Send</button>
  </form>
</div>
<script>
const log = document.getElementById('log');
const statusEl = document.getElementById('status');
const form = document.getElementById('form');
const speakerInput = document.getElementById('speaker');
const textInput = document.getElementById('text');
const sendButton = document.getElementById('send');
let ws;

function classify(type, speaker) {
  const s = (speaker || '').toLowerCase();
  if (s.includes('nova') || type === 'agent_response') return 'nova';
  if (type === 'system') return 'system';
  return 'user';
}

function copyText(str, btn) {
  // Modern secure-context path
  if (navigator.clipboard && navigator.clipboard.writeText && window.isSecureContext) {
    navigator.clipboard.writeText(str).then(() => {
      btn.textContent = 'Copied';
      setTimeout(() => { btn.textContent = 'Copy'; }, 1200);
    }).catch(() => legacyCopy(str, btn));
    return;
  }
  // Plain-HTTP fallback
  legacyCopy(str, btn);
}

function legacyCopy(str, btn) {
  const ta = document.createElement('textarea');
  ta.value = str;
  ta.style.position = 'fixed';
  ta.style.top = '-1000px';
  document.body.appendChild(ta);
  ta.focus();
  ta.select();
  try {
    document.execCommand('copy');
    btn.textContent = 'Copied';
    setTimeout(() => { btn.textContent = 'Copy'; }, 1200);
  } catch (e) {
    btn.textContent = 'Copy failed';
    setTimeout(() => { btn.textContent = 'Copy'; }, 1200);
  }
  document.body.removeChild(ta);
}

function makeCodeBox(bodyText) {
  const wrap = document.createElement('div');
  wrap.className = 'codewrap';

  const btn = document.createElement('button');
  btn.className = 'copybtn';
  btn.type = 'button';
  btn.textContent = 'Copy';

  const pre = document.createElement('pre');
  const code = document.createElement('code');
  code.textContent = bodyText.replace(/\s+$/, '');

  btn.addEventListener('click', () => copyText(code.textContent, btn));

  pre.appendChild(code);
  wrap.appendChild(btn);
  wrap.appendChild(pre);
  return wrap;
}

function looksLikeCode(text) {
  const lines = text.split('\n');
  if (lines.length < 2) return false;
  let hits = 0;
  const codeSignals = /[{};=]|^\s{2,}\S|=>|\bfunc\b|\bdef\b|\bclass\b|\bimport\b|\breturn\b|\bconst\b|\bvar\b|<\/?[a-z]+>|^\s*[#\/]{1,2}\s/;
  for (const l of lines) {
    if (codeSignals.test(l)) hits++;
  }
  return hits >= Math.max(2, Math.floor(lines.length * 0.4));
}

function renderBody(container, text) {
  container.innerHTML = '';
  const fence = String.fromCharCode(96, 96, 96);
  const parts = (text || '').split(fence);

  parts.forEach((part, i) => {
    if (i % 2 === 1) {
      // Explicitly fenced code
      let bodyText = part;
      const nl = bodyText.indexOf('\n');
      if (nl !== -1) {
        const firstLine = bodyText.slice(0, nl).trim();
        if (/^[a-zA-Z0-9_+-]{1,20}$/.test(firstLine)) {
          bodyText = bodyText.slice(nl + 1);
        }
      }
      container.appendChild(makeCodeBox(bodyText));
    } else if (part.length) {
      // Un-fenced text: box only if it looks like code
      if (looksLikeCode(part)) {
        container.appendChild(makeCodeBox(part));
      } else {
        const span = document.createElement('div');
        span.className = 'text';
        span.textContent = part;
        container.appendChild(span);
      }
    }
  });
}

function addMessage(msg) {
  const div = document.createElement('div');
  div.className = 'msg ' + classify(msg.type, msg.speaker);
  const when = msg.time ? new Date(msg.time).toLocaleTimeString() : '';
  div.innerHTML = '<div class="meta"><span class="speaker"></span> <span></span></div><div class="body"></div>';
  div.querySelector('.speaker').textContent = msg.speaker || 'Unknown';
  div.querySelector('.meta span:last-child').textContent = when ? ' • ' + when : '';
  renderBody(div.querySelector('.body'), msg.text || '');
  log.appendChild(div);
  log.scrollTop = log.scrollHeight;
}

function connect() {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  // Connects to the virtual path /nova/ws mapped by your proxy
  ws = new WebSocket(proto + '//' + location.host + '/nova/ws');
  ws.onopen = () => {
    statusEl.textContent = 'connected';
    sendButton.disabled = false;
  };
  ws.onclose = () => {
    statusEl.textContent = 'disconnected - retrying';
    sendButton.disabled = true;
    setTimeout(connect, 1500);
  };
  ws.onerror = () => {
    statusEl.textContent = 'websocket error';
  };
  ws.onmessage = ev => {
    try { addMessage(JSON.parse(ev.data)); } catch (e) {}
  };
}

form.addEventListener('submit', ev => {
  ev.preventDefault();
  const text = textInput.value.trim();
  const speaker = speakerInput.value.trim() || 'Web';
  if (!text || !ws || ws.readyState !== WebSocket.OPEN) return;
  ws.send(JSON.stringify({ type: 'user_message', speaker, text }));
  textInput.value = '';
  textInput.focus();
});

sendButton.disabled = true;
connect();
</script>
</body>
</html>`