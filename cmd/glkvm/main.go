package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"
)

const version = "1.1.0"

// hostConfig describes one machine controlled through its own mnas and
// WOL target. Empty fields fall back to the matching MNAS_*/TOKEN/URR_ARG
// environment variable, so a single-host setup needs no hosts file at all.
type hostConfig struct {
	Name               string `json:"name"`
	Host               string `json:"host"`
	Port               string `json:"port"`
	Scheme             string `json:"scheme"`
	PathPrefix         string `json:"path_prefix"`
	Token              string `json:"token"`
	CAFile             string `json:"ca_file"`
	InsecureSkipVerify *bool  `json:"insecure_skip_verify"`
	WakeArg            string `json:"urr_arg"`
}

var hostNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// resolve fills the empty fields from the environment defaults.
func (c *hostConfig) resolve(fromFile bool) {
	defHost := "mnas"
	if fromFile {
		defHost = c.Name
	}
	c.Host = firstNonEmpty(c.Host, os.Getenv("MNAS_HOST"), defHost)
	if fromFile && c.Host == "" {
		c.Host = c.Name
	}
	c.Port = firstNonEmpty(c.Port, os.Getenv("MNAS_PORT"), "80")
	c.Scheme = firstNonEmpty(c.Scheme, os.Getenv("MNAS_SCHEME"), "http")
	c.PathPrefix = strings.TrimSuffix(firstNonEmpty(c.PathPrefix, os.Getenv("MNAS_PATH_PREFIX")), "/")
	c.Token = firstNonEmpty(c.Token, os.Getenv("TOKEN"))
	c.CAFile = firstNonEmpty(c.CAFile, os.Getenv("MNAS_CA_FILE"))
	c.WakeArg = firstNonEmpty(c.WakeArg, os.Getenv("URR_ARG"), c.Name)
	if c.InsecureSkipVerify == nil {
		v, _ := strconv.ParseBool(os.Getenv("MNAS_INSECURE_SKIP_VERIFY"))
		c.InsecureSkipVerify = &v
	}
}

// loadHostConfigs reads URR_GUI_HOSTS_FILE (a JSON array of hostConfig). If
// it is unset, the legacy single-host environment configuration is used.
func loadHostConfigs() ([]hostConfig, error) {
	path := os.Getenv("URR_GUI_HOSTS_FILE")
	if path == "" {
		c := hostConfig{Name: "default", WakeArg: envOr("URR_ARG", "mnasx")}
		c.resolve(false)
		return []hostConfig{c}, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read URR_GUI_HOSTS_FILE: %w", err)
	}
	var cfgs []hostConfig
	if err := json.Unmarshal(b, &cfgs); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if len(cfgs) == 0 {
		return nil, fmt.Errorf("%s: no hosts defined", path)
	}
	seen := map[string]bool{}
	for i := range cfgs {
		c := &cfgs[i]
		if !hostNameRe.MatchString(c.Name) {
			return nil, fmt.Errorf("%s: invalid host name %q (use letters, digits, . _ -)", path, c.Name)
		}
		if seen[c.Name] {
			return nil, fmt.Errorf("%s: duplicate host name %q", path, c.Name)
		}
		seen[c.Name] = true
		c.resolve(true)
	}
	return cfgs, nil
}

// baseURL builds the base URL of the host's mnas service, e.g.
// "https://192.168.0.150/wol" when mnas sits behind an nginx proxy at a
// path prefix.
func (c *hostConfig) baseURL() string {
	return fmt.Sprintf("%s://%s:%s%s", c.Scheme, c.Host, c.Port, c.PathPrefix)
}

// client returns an http.Client configured to reach mnas, optionally
// trusting a self-signed certificate via ca_file or, as a last resort,
// skipping verification via insecure_skip_verify.
func (c *hostConfig) client() (*http.Client, error) {
	client := &http.Client{Timeout: 30 * time.Second}

	insecure := *c.InsecureSkipVerify
	if !insecure && c.CAFile == "" {
		return client, nil
	}

	tlsConfig := &tls.Config{}
	if insecure {
		tlsConfig.InsecureSkipVerify = true
	} else {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("CA file %s: no certificates found", c.CAFile)
		}
		tlsConfig.RootCAs = pool
	}
	client.Transport = &http.Transport{TLSClientConfig: tlsConfig}
	return client, nil
}

//go:embed templates
var templates embed.FS

//go:embed static
var staticFS embed.FS

type State string

const (
	StateUnknown   State = "unknown"
	StateAwake     State = "awake"
	StateSuspended State = "suspended"
)

func (s State) valid() bool {
	return s == StateUnknown || s == StateAwake || s == StateSuspended
}

func stateFile() string {
	if v := os.Getenv("URR_STATE_FILE"); v != "" {
		return v
	}
	return "./state.json"
}

type stateSnapshot struct {
	State  State  `json:"state"`
	Reason string `json:"reason"`
	At     string `json:"at"`
}

// stateDoc is the persisted file: one snapshot per host. The pre-multi-host
// format (a bare snapshot at the top level) is still read, into the first
// host.
type stateDoc struct {
	Hosts map[string]stateSnapshot `json:"hosts"`
	stateSnapshot
}

var saveMu sync.Mutex

// saveState persists every host's state to the state file.
func saveState() {
	saveMu.Lock()
	defer saveMu.Unlock()
	doc := struct {
		Hosts map[string]stateSnapshot `json:"hosts"`
	}{Hosts: map[string]stateSnapshot{}}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, h := range hosts {
		s, reason := h.Get()
		doc.Hosts[h.Name] = stateSnapshot{State: s, Reason: reason, At: now}
	}
	b, _ := json.Marshal(doc)
	f := stateFile()
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		log.Printf("persist state: mkdir: %v", err)
		return
	}
	if err := os.WriteFile(f, b, 0o644); err != nil {
		log.Printf("persist state: %v", err)
	}
}

// loadState restores the persisted state of the hosts named in snaps, and
// reports whether it restored anything.
func loadState(h *host, doc *stateDoc, first bool) bool {
	snap, ok := doc.Hosts[h.Name]
	if !ok && first && doc.State.valid() && doc.State != "" {
		snap, ok = doc.stateSnapshot, true
	}
	if !ok || !snap.State.valid() {
		return false
	}
	h.Set(snap.State, snap.Reason+" (restored from file)")
	return true
}

// queryMnasStatus asks the host's mnas service for the current power state
// of the machine it controls ("awake" | "suspended" in the response body).
func (h *host) queryMnasStatus() (State, error) {
	req, err := http.NewRequest(http.MethodGet, h.baseURL()+"/status", nil)
	if err != nil {
		return StateUnknown, err
	}
	if h.Token != "" {
		req.Header.Set("Authorization", "Bearer "+h.Token)
	}

	client, err := h.client()
	if err != nil {
		return StateUnknown, err
	}
	client.Timeout = 10 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		return StateUnknown, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return StateUnknown, fmt.Errorf("mnas status: %s", resp.Status)
	}
	switch State(bytes.TrimSpace(body)) {
	case StateAwake, StateSuspended:
		return State(bytes.TrimSpace(body)), nil
	default:
		return StateUnknown, fmt.Errorf("mnas status: unrecognized body %q", bytes.TrimSpace(body))
	}
}

// machine is a tiny in-memory state machine with a mutex so handler
// goroutines can read/write state concurrently.
type machine struct {
	mu     sync.RWMutex
	state  State
	reason string
	susAt  time.Time
}

// suspendGrace is how long after an accepted suspend the host is still
// assumed to be going to sleep, even if mnas still answers.
const suspendGrace = 20 * time.Second

func (m *machine) suspendedAt() time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.susAt
}

func (m *machine) markSuspended() {
	m.mu.Lock()
	m.susAt = time.Now()
	m.mu.Unlock()
}

func (m *machine) Get() (State, string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.state, m.reason
}

// host is one controlled machine: its configuration plus its own state.
type host struct {
	hostConfig
	machine
}

func (h *host) Set(s State, reason string) {
	h.mu.Lock()
	if h.state != s {
		log.Printf("state[%s]: %s -> %s (%s)", h.Name, h.state, s, reason)
	}
	h.state, h.reason = s, reason
	h.mu.Unlock()
	saveState()
}

// hosts is fixed after startup, so it is read without locking.
var hosts []*host

func findHost(name string) *host {
	for _, h := range hosts {
		if h.Name == name {
			return h
		}
	}
	return nil
}

type ButtonInfo struct {
	Label     string
	Href      string
	Suspended bool
}

func (s State) button(name string) ButtonInfo {
	prefix := "/h/" + name
	if s == StateSuspended || s == StateUnknown {
		return ButtonInfo{Label: "Wake", Href: prefix + "/wake", Suspended: true}
	}
	return ButtonInfo{Label: "Suspend", Href: prefix + "/suspend"}
}

type hostView struct {
	Name   string
	State  string
	Reason string
	Btn    ButtonInfo
}

type pageInfo struct {
	Hosts   []hostView
	Version string
}

var pageTmpl = template.Must(template.ParseFS(templates, "templates/index.html"))

// refreshState re-queries mnas for the host's live status and updates the
// cached state from it. mnas can only answer while the machine is actually
// running, so an unreachable mnas on a host believed awake is the
// signature of it being asleep, and the UI should offer Wake.
func (h *host) refreshState() {
	// The machine keeps answering for a few seconds after a suspend is
	// accepted; don't let that flip the state back to awake.
	if s, _ := h.Get(); s == StateSuspended && time.Since(h.suspendedAt()) < suspendGrace {
		return
	}
	s, err := h.queryMnasStatus()
	if err == nil {
		h.Set(s, "queried from "+h.Name)
		return
	}
	if cur, _ := h.Get(); cur == StateAwake {
		h.Set(StateSuspended, "mnas unreachable, assumed asleep")
	}
}

// refreshAll refreshes every host concurrently, so one unreachable
// (sleeping) host does not delay the others.
func refreshAll() {
	var wg sync.WaitGroup
	for _, h := range hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.refreshState()
		}()
	}
	wg.Wait()
}

func (h *host) view() hostView {
	s, reason := h.Get()
	return hostView{Name: h.Name, State: string(s), Reason: reason, Btn: s.button(h.Name)}
}

func rootHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	refreshAll()
	data := pageInfo{Version: version}
	for _, h := range hosts {
		data.Hosts = append(data.Hosts, h.view())
	}
	if err := pageTmpl.Execute(w, data); err != nil {
		log.Printf("exec template: %v", err)
	}
}

type wakeResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Error    string `json:"error,omitempty"`
}

func (h *host) runWake() wakeResult {
	name := envOr("URR_CMD", "urr")

	args := []string{h.WakeArg}
	if hostsFile := os.Getenv("URR_HOSTS_FILE"); hostsFile != "" {
		args = []string{"-f", hostsFile, h.WakeArg}
	}

	// exec.Command finds the binary in PATH before running it
	cmd := exec.Command(name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	res := wakeResult{Stdout: stdout.String(), Stderr: stderr.String()}
	if err == nil {
		res.ExitCode = 0
	} else if ee, ok := err.(*exec.ExitError); ok {
		res.ExitCode = ee.ExitCode()
	} else {
		res.Error = err.Error()
	}
	return res
}

// hostHandler adapts a per-host handler to the /h/{name}/... routes,
// answering 404 for an unknown name.
func hostHandler(fn func(*host, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := findHost(r.PathValue("name"))
		if h == nil {
			httpError(w, http.StatusNotFound, fmt.Errorf("unknown host %q", r.PathValue("name")))
			return
		}
		fn(h, w, r)
	}
}

// defaultHandler serves the legacy un-prefixed routes for the first host.
func defaultHandler(fn func(*host, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { fn(hosts[0], w, r) }
}

func suspendHandler(h *host, w http.ResponseWriter, r *http.Request) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, h.baseURL()+"/suspend", nil)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err)
		return
	}
	if h.Token != "" {
		req.Header.Set("Authorization", "Bearer "+h.Token)
	}

	client, err := h.client()
	if err != nil {
		httpError(w, http.StatusInternalServerError, err)
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		h.Set(StateUnknown, "mnas unreachable")
		httpError(w, http.StatusBadGateway, err)
		return
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	// Content-Type must be set before WriteHeader - Go silently drops
	// headers set afterward.
	if ctype := resp.Header.Get("Content-Type"); ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		h.markSuspended()
		h.Set(StateSuspended, "mnas confirmed suspend")
		w.WriteHeader(http.StatusOK)
	} else {
		h.Set(StateUnknown, "mnas returned "+resp.Status)
		w.WriteHeader(http.StatusBadGateway)
	}

	if len(body) > 0 {
		_, _ = w.Write(body)
	}
}

func wakeHandler(h *host, w http.ResponseWriter, r *http.Request) {
	res := h.runWake()
	// Content-Type must be set before WriteHeader.
	w.Header().Set("Content-Type", "application/json")
	switch {
	case res.Error != "":
		h.Set(StateUnknown, res.Error)
		w.WriteHeader(http.StatusInternalServerError)
	case res.ExitCode != 0:
		h.Set(StateUnknown, fmt.Sprintf("urr exited with %d", res.ExitCode))
		w.WriteHeader(http.StatusBadGateway)
	default:
		h.Set(StateAwake, "wake acknowledged")
		w.WriteHeader(http.StatusOK)
	}
	_ = json.NewEncoder(w).Encode(res)
}

func stateHandler(h *host, w http.ResponseWriter, r *http.Request) {
	h.refreshState()
	s, reason := h.Get()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"name":   h.Name,
		"state":  string(s),
		"reason": reason,
		"action": s.button(h.Name).Href,
	})
}

// statesHandler reports every host's state as a JSON array.
func statesHandler(w http.ResponseWriter, r *http.Request) {
	refreshAll()
	out := make([]map[string]string, 0, len(hosts))
	for _, h := range hosts {
		s, reason := h.Get()
		out = append(out, map[string]string{
			"name":   h.Name,
			"state":  string(s),
			"reason": reason,
			"action": s.button(h.Name).Href,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func httpError(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func main() {
	addr := envOr("ADDR", ":8080")

	cfgs, err := loadHostConfigs()
	if err != nil {
		log.Fatal(err)
	}
	var doc stateDoc
	haveDoc := false
	if b, err := os.ReadFile(stateFile()); err == nil {
		haveDoc = json.Unmarshal(b, &doc) == nil
	}
	for i, c := range cfgs {
		hosts = append(hosts, &host{hostConfig: c, machine: machine{state: StateUnknown, reason: "not set"}})
		h := hosts[i]
		// Startup: authoritative source is mnas; fall back to the persisted file.
		if s, err := h.queryMnasStatus(); err == nil {
			h.Set(s, "queried from "+h.Name+" at boot")
		} else if haveDoc && loadState(h, &doc, i == 0) {
			log.Printf("boot[%s]: mnas unreachable (%v), restored state from %s", h.Name, err, stateFile())
		} else {
			log.Printf("boot[%s]: mnas unreachable (%v), no persisted state, starting unknown", h.Name, err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", rootHandler)
	mux.HandleFunc("/states", statesHandler)
	mux.HandleFunc("/h/{name}/state", hostHandler(stateHandler))
	mux.HandleFunc("/h/{name}/suspend", hostHandler(suspendHandler))
	mux.HandleFunc("/h/{name}/wake", hostHandler(wakeHandler))
	// Un-prefixed routes act on the first host, for single-host callers.
	mux.HandleFunc("/state", defaultHandler(stateHandler))
	mux.HandleFunc("/suspend", defaultHandler(suspendHandler))
	mux.HandleFunc("/wake", defaultHandler(wakeHandler))
	mux.HandleFunc("/css/milligram.css", func(w http.ResponseWriter, r *http.Request) {
		b, err := staticFS.ReadFile("static/milligram.css")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/css")
		_, _ = w.Write(b)
	})

	log.Printf("urr-gui v%s listening on %s (%d host(s))", version, addr, len(hosts))
	log.Fatal(http.ListenAndServe(addr, mux))
}
