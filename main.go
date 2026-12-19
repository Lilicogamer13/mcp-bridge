// mcp-bridge exposes local stdio MCP servers over streamable HTTP.
//
// Each server in the config gets a route, /mcp/<name>. A client that
// POSTs an initialize request spawns the configured command and gets an
// Mcp-Session-Id back. Later requests with that header go to the same
// subprocess, so server state (shots, recordings, open documents)
// survives between calls. JSON-RPC passes through untouched, the bridge
// only translates transports.
package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ServerCfg struct {
	Command []string
	Env     map[string]string
	Cwd     string
}

type Config struct {
	Listen  string
	Token   string
	Servers map[string]*ServerCfg
}

// Minimal TOML subset: [servers.name], key = "str", key = ["a","b"],
// env = { K = "v", ... } possibly multi-line. Enough for this config.
func parseConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{Listen: "127.0.0.1:8734", Servers: map[string]*ServerCfg{}}
	var cur *ServerCfg
	lines := strings.Split(string(data), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(stripComment(lines[i]))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[servers.") && strings.HasSuffix(line, "]") {
			name := strings.TrimSuffix(strings.TrimPrefix(line, "[servers."), "]")
			cur = &ServerCfg{Env: map[string]string{}}
			cfg.Servers[name] = cur
			continue
		}
		if line == "[bridge]" {
			cur = nil
			continue
		}
		eq := strings.Index(line, "=")
		if eq < 0 {
			return nil, fmt.Errorf("bad line %d: %s", i+1, line)
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		for (strings.HasPrefix(val, "{") && !strings.HasSuffix(val, "}")) ||
			(strings.HasPrefix(val, "[") && !strings.HasSuffix(val, "]")) {
			i++
			if i >= len(lines) {
				return nil, fmt.Errorf("unterminated value for %s", key)
			}
			val += " " + strings.TrimSpace(stripComment(lines[i]))
		}
		if cur == nil {
			switch key {
			case "listen":
				cfg.Listen = unquote(val)
			case "token":
				cfg.Token = unquote(val)
			}
			continue
		}
		switch key {
		case "command":
			cur.Command = parseStringArray(val)
		case "cwd":
			cur.Cwd = unquote(val)
		case "env":
			cur.Env = parseInlineTable(val)
		}
	}
	return cfg, nil
}

func stripComment(s string) string {
	inStr := false
	for i, c := range s {
		if c == '"' {
			inStr = !inStr
		}
		if c == '#' && !inStr {
			return s[:i]
		}
	}
	return s
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if u, err := strconv.Unquote(s); err == nil {
		return u
	}
	return strings.Trim(s, `"'`)
}

func splitTop(s string) []string {
	var parts []string
	depth, inStr, start := 0, false, 0
	for i, c := range s {
		switch {
		case c == '"':
			inStr = !inStr
		case !inStr && (c == '[' || c == '{'):
			depth++
		case !inStr && (c == ']' || c == '}'):
			depth--
		case !inStr && depth == 0 && c == ',':
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func parseStringArray(s string) []string {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(s), "["), "]"))
	if s == "" {
		return nil
	}
	var out []string
	for _, p := range splitTop(s) {
		out = append(out, unquote(p))
	}
	return out
}

func parseInlineTable(s string) map[string]string {
	out := map[string]string{}
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(s), "{"), "}"))
	if s == "" {
		return out
	}
	for _, p := range splitTop(s) {
		eq := strings.Index(p, "=")
		if eq < 0 {
			continue
		}
		out[strings.TrimSpace(p[:eq])] = unquote(p[eq+1:])
	}
	return out
}

// resolveEnv expands ${HYPRLAND_INSTANCE_SIGNATURE} to the newest Hyprland
// instance dir, so the config survives relogins.
func resolveEnv(v string) string {
	if !strings.Contains(v, "${HYPRLAND_INSTANCE_SIGNATURE}") {
		return v
	}
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		runtime = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	entries, err := os.ReadDir(filepath.Join(runtime, "hypr"))
	sig := ""
	if err == nil && len(entries) > 0 {
		sort.Slice(entries, func(a, b int) bool {
			ia, _ := entries[a].Info()
			ib, _ := entries[b].Info()
			return ia.ModTime().After(ib.ModTime())
		})
		sig = entries[0].Name()
	}
	return strings.ReplaceAll(v, "${HYPRLAND_INSTANCE_SIGNATURE}", sig)
}

type session struct {
	id     string
	name   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	mu     sync.Mutex
	pend   map[string]chan json.RawMessage
	notify []chan json.RawMessage
	last   time.Time
	dead   bool
}

// readLoop routes subprocess stdout: responses go to the request waiting
// on that id, notifications and server-initiated requests go to SSE
// subscribers.
func (s *session) readLoop(stdout io.Reader) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		json.Unmarshal(line, &msg)
		s.mu.Lock()
		if len(msg.ID) > 0 && msg.Method == "" {
			if ch, ok := s.pend[string(msg.ID)]; ok {
				delete(s.pend, string(msg.ID))
				ch <- line
			}
		} else {
			for _, ch := range s.notify {
				select {
				case ch <- line:
				default:
				}
			}
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	s.dead = true
	for id, ch := range s.pend {
		delete(s.pend, id)
		close(ch)
	}
	s.mu.Unlock()
}

func (s *session) send(raw json.RawMessage) (json.RawMessage, bool, error) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	json.Unmarshal(raw, &msg)
	isReq := len(msg.ID) > 0 && msg.Method != ""
	var ch chan json.RawMessage
	if isReq {
		ch = make(chan json.RawMessage, 1)
		s.mu.Lock()
		s.pend[string(msg.ID)] = ch
		s.mu.Unlock()
	}
	s.mu.Lock()
	s.last = time.Now()
	_, err := s.stdin.Write(append(raw, '\n'))
	s.mu.Unlock()
	if err != nil {
		return nil, isReq, err
	}
	if !isReq {
		return nil, false, nil
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, true, fmt.Errorf("server exited")
		}
		return resp, true, nil
	case <-time.After(10 * time.Minute):
		return nil, true, fmt.Errorf("timeout")
	}
}

type bridge struct {
	cfg      *Config
	mu       sync.Mutex
	sessions map[string]*session
}

func (b *bridge) newSession(name string, sc *ServerCfg) (*session, error) {
	cmd := exec.Command(sc.Command[0], sc.Command[1:]...)
	if sc.Cwd != "" {
		cmd.Dir = sc.Cwd
	}
	env := os.Environ()
	for k, v := range sc.Env {
		env = append(env, k+"="+resolveEnv(v))
	}
	cmd.Env = env
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	buf := make([]byte, 16)
	rand.Read(buf)
	s := &session{
		id: hex.EncodeToString(buf), name: name, cmd: cmd, stdin: stdin,
		pend: map[string]chan json.RawMessage{}, last: time.Now(),
	}
	go s.readLoop(stdout)
	go cmd.Wait()
	b.mu.Lock()
	b.sessions[s.id] = s
	b.mu.Unlock()
	log.Printf("session %s started %s (pid %d)", s.id[:8], name, cmd.Process.Pid)
	return s, nil
}

func (b *bridge) kill(s *session) {
	b.mu.Lock()
	delete(b.sessions, s.id)
	b.mu.Unlock()
	s.stdin.Close()
	if s.cmd.Process != nil {
		s.cmd.Process.Kill()
	}
	log.Printf("session %s (%s) ended", s.id[:8], s.name)
}

// reaper kills sessions that died or sat idle for 30 minutes, so a
// forgotten client does not leave MCP servers running forever.
func (b *bridge) reaper() {
	for range time.Tick(time.Minute) {
		b.mu.Lock()
		var stale []*session
		for _, s := range b.sessions {
			s.mu.Lock()
			if s.dead || time.Since(s.last) > 30*time.Minute {
				stale = append(stale, s)
			}
			s.mu.Unlock()
		}
		b.mu.Unlock()
		for _, s := range stale {
			b.kill(s)
		}
	}
}

func rpcError(w http.ResponseWriter, status, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":null,"error":{"code":%d,"message":%q}}`, code, message)
}

func (b *bridge) handler(w http.ResponseWriter, r *http.Request) {
	if b.cfg.Token != "" {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(b.cfg.Token)) != 1 {
			rpcError(w, 401, -32001, "bad or missing bearer token")
			return
		}
	}
	name := strings.TrimPrefix(r.URL.Path, "/mcp/")
	sc, ok := b.cfg.Servers[name]
	if !ok || len(sc.Command) == 0 {
		rpcError(w, 404, -32002, "unknown mcp server: "+name)
		return
	}
	sid := r.Header.Get("Mcp-Session-Id")
	var s *session
	if sid != "" {
		b.mu.Lock()
		s = b.sessions[sid]
		b.mu.Unlock()
		if s == nil || s.name != name {
			rpcError(w, 404, -32001, "session not found")
			return
		}
	}

	switch r.Method {
	case http.MethodDelete:
		if s != nil {
			b.kill(s)
		}
		w.WriteHeader(204)
	case http.MethodGet:
		// SSE stream for server-initiated messages.
		if s == nil {
			rpcError(w, 400, -32000, "Mcp-Session-Id required")
			return
		}
		fl, ok := w.(http.Flusher)
		if !ok {
			rpcError(w, 500, -32000, "no flush")
			return
		}
		ch := make(chan json.RawMessage, 16)
		s.mu.Lock()
		s.notify = append(s.notify, ch)
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			for i, c := range s.notify {
				if c == ch {
					s.notify = append(s.notify[:i], s.notify[i+1:]...)
				}
			}
			s.mu.Unlock()
		}()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		fl.Flush()
		for {
			select {
			case msg := <-ch:
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
				fl.Flush()
			case <-r.Context().Done():
				return
			case <-time.After(25 * time.Second):
				fmt.Fprint(w, ": ping\n\n")
				fl.Flush()
			}
		}
	case http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024*1024))
		if err != nil {
			rpcError(w, 400, -32700, "read body")
			return
		}
		var probe struct {
			Method string `json:"method"`
		}
		json.Unmarshal(body, &probe)
		if s == nil {
			if probe.Method != "initialize" {
				rpcError(w, 400, -32000, "first request must be initialize")
				return
			}
			s, err = b.newSession(name, sc)
			if err != nil {
				rpcError(w, 500, -32000, "spawn: "+err.Error())
				return
			}
			w.Header().Set("Mcp-Session-Id", s.id)
		}
		resp, isReq, err := s.send(body)
		if err != nil {
			rpcError(w, 502, -32000, err.Error())
			return
		}
		if !isReq {
			w.WriteHeader(202)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(resp)
	default:
		rpcError(w, 405, -32000, "method not allowed")
	}
}

func main() {
	home, _ := os.UserHomeDir()
	cfgPath := filepath.Join(home, ".config", "mcp-bridge", "servers.toml")
	if len(os.Args) > 1 {
		cfgPath = os.Args[1]
	}
	cfg, err := parseConfig(cfgPath)
	if err != nil {
		log.Fatalf("config %s: %v", cfgPath, err)
	}
	names := []string{}
	for n := range cfg.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	b := &bridge{cfg: cfg, sessions: map[string]*session{}}
	go b.reaper()
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp/", b.handler)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "ok servers=%s\n", strings.Join(names, ","))
	})
	log.Printf("mcp-bridge listening on %s, servers: %s", cfg.Listen, strings.Join(names, ", "))
	log.Fatal(http.ListenAndServe(cfg.Listen, mux))
}
