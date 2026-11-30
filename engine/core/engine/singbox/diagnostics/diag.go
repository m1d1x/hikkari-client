// Package diag dumps everything we might need to debug a user's machine
// remotely into the engine log: OS/network state, the effective sing-box
// config (secrets redacted), live connections with their process and
// outbound, and UDP/STUN probes that tell whether WebRTC-style traffic
// actually goes through the tunnel.
//
// Every line is prefixed with "[diag:<section>]" so a pasted log can be
// grepped. Nothing here changes system state — it only reads.
package diag

import (
	"NekkoVPN/core/voiceprobe"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Logger is the slice of core/logging we need.
type Logger interface {
	Logf(format string, args ...interface{})
}

var clashBase = "http://127.0.0.1:9090" // a var so tests can answer for the core

// stunTargets are public STUN servers. The binding response carries the
// public address the server saw us from — the key signal for "did this UDP
// packet leave through the VPN or through the ISP directly".
var stunTargets = []string{
	"stun.l.google.com:19302",
	"stun.cloudflare.com:3478",
}

// Runner owns one diagnostic session per VPN start.
type Runner struct {
	log        Logger
	configPath string

	mu       sync.Mutex
	cancel   context.CancelFunc
	stunAddr []string // resolved before the TUN comes up (fake-ip afterwards)
	ifaces   []physIface

	reachAllowed func() bool // tester mode; see reach.go
	reachAt      time.Time   // last reach round
	loadAt       time.Time   // last load round; see load.go
	loadBusy     bool        // a load round is running
	loadMobile   bool        // the last round found a mobile network

	voiceAddr    string    // voiceTarget resolved before the TUN comes up; see voice.go
	voiceTunAddr string    // the core's inbound for the probe; a var for tests
	baseNet      string    // the network the tunnel-down baseline was seen from
	voiceAt      time.Time // last voice round
	voiceBusy    bool      // a voice round is running
	voiceMobile  bool      // the last voice round found a mobile network

	destKey destKey // see dest.go

	wake *wakeState // an episode after a wake or a dead start; see wake.go
}

type physIface struct {
	Name string
	IP   net.IP
}

// New builds a Runner. configPath is the sing-box config.json.
func New(log Logger, configPath string) *Runner {
	return &Runner{log: log, configPath: configPath, voiceTunAddr: voiceprobe.Address()}
}

// Baseline snapshots the machine while the tunnel is down (call at engine
// init, in a goroutine — the Windows commands take ~10–20s in total):
// system info, interfaces, routes, other VPN software, direct STUN.
func (r *Runner) Baseline() {
	r.log.Logf("[diag] ===== baseline snapshot (tunnel down) =====")
	r.sysInfo()
	r.resolveStun()
	base := netOf(publicIP(nil, r.stunList()))
	r.mu.Lock()
	r.baseNet = base
	r.mu.Unlock()
	r.goInterfaces("pre")
	r.stunRound("direct/no-vpn")
	runCommands(r.log, "pre", preCommands())
	r.log.Logf("[diag] ===== baseline done =====")
}

// snapshotReachTimeout bounds the per-profile round inside a snapshot.
const snapshotReachTimeout = time.Minute

// ProbeNow measures the selected profile right after a switch.
func (r *Runner) ProbeNow() {
	r.log.Logf("[diag] ----- probe after a profile switch -----")
	r.proxyDelay()
	r.connections(false)
}

// Snapshot is one round on request, tunnel up or down: the machine, its
// interfaces and routes, UDP, and with the tunnel up the server's delay and
// every live connection, a browser's TCP included. It takes as long as
// Baseline, ~10–20s on Windows.
func (r *Runner) Snapshot(tunnelUp bool) {
	r.log.Logf("[diag] ===== snapshot on request (tunnel up: %v) =====", tunnelUp)
	r.sysInfo()
	r.resolveStun()
	r.goInterfaces("snapshot")
	if tunnelUp {
		r.stunRound("tun/default-route")
		for _, pi := range physicalIfaces() {
			r.stunBound(pi)
		}
		r.proxyDelay()
		r.connections(true)
		runCommands(r.log, "snapshot", postCommands())
		// Every profile from the physical card, not only the selected one.
		ctx, cancel := context.WithTimeout(context.Background(), snapshotReachTimeout)
		defer cancel()
		r.reachRound(ctx, physicalIfaces())
	} else {
		r.stunRound("direct/no-vpn")
		runCommands(r.log, "snapshot", preCommands())
	}
	r.log.Logf("[diag] ===== snapshot done =====")
}

// AfterStart logs the effective config and launches the background loop:
// post-start snapshot, then periodic probes + connection dumps for 10
// minutes. Cancelled by Stop or the next AfterStart.
func (r *Runner) AfterStart(parent context.Context) {
	r.dumpConfig()
	r.mu.Lock()
	if r.cancel != nil {
		r.cancel()
	}
	ctx, cancel := context.WithCancel(parent)
	r.cancel = cancel
	r.mu.Unlock()
	go r.loop(ctx)
}

// Stop ends the background loop (VPN stopped).
func (r *Runner) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
}

func (r *Runner) loop(ctx context.Context) {
	if !sleepCtx(ctx, 5*time.Second) {
		return
	}
	r.log.Logf("[diag] ===== post-start snapshot =====")
	r.mu.Lock()
	r.ifaces = physicalIfaces()
	r.mu.Unlock()
	r.clashInfo()
	r.goInterfaces("post")
	runCommands(r.log, "post", postCommands())
	runCommands(r.log, "dnsflood", dnsFloodCommands())
	// Before the rounds below, which may run for minutes: a dead start is the
	// moment to look, and a machine may sleep while they run.
	r.startWake(ctx, "start", 0)
	go r.watchWake(ctx)
	r.probeRound(ctx)
	r.maybeReach(ctx)
	r.maybeVoice(ctx)
	r.maybeLoad(ctx)

	// Dense for the first 10 minutes, then once a minute for the whole
	// session: degradations show up after 20+ minutes too, and a log that
	// stops early cannot show what changed.
	started := time.Now()
	tick := 0
	for {
		every := 20 * time.Second
		if time.Since(started) > 10*time.Minute {
			every = time.Minute
		}
		if !sleepCtx(ctx, every) {
			return
		}
		tick++
		r.log.Logf("[diag] ----- periodic #%d (%s in) -----", tick, time.Since(started).Round(time.Second))
		r.connections(false)
		runCommands(r.log, "periodic", periodicCommands())
		runCommands(r.log, "dnsflood", dnsFloodCommands())
		if time.Since(started) <= 10*time.Minute && tick%3 == 0 || tick%5 == 0 {
			r.probeRound(ctx)
		}
		r.maybeReach(ctx)
		r.maybeVoice(ctx)
		r.maybeLoad(ctx)
	}
}

func (r *Runner) probeRound(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	r.stunRound("tun/default-route")
	// WebRTC binds sockets to each physical NIC address. If these probes
	// succeed and report the ISP IP, voice traffic is leaking past the TUN.
	r.mu.Lock()
	ifaces := r.ifaces
	r.mu.Unlock()
	for _, pi := range ifaces {
		r.stunBound(pi)
	}
	r.proxyDelay()
	r.connections(false)
}

// ---------------------------------------------------------------- system

func (r *Runner) sysInfo() {
	host, _ := os.Hostname()
	exe, _ := os.Executable()
	r.log.Logf("[diag:sys] goos=%s goarch=%s cpus=%d host=%s exe=%s go=%s",
		runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), host, exe, runtime.Version())
	r.log.Logf("[diag:sys] tz=%s now=%s", time.Now().Location(), time.Now().Format(time.RFC3339))
}

func (r *Runner) goInterfaces(stage string) {
	ifs, err := net.Interfaces()
	if err != nil {
		r.log.Logf("[diag:ifaces/%s] error: %v", stage, err)
		return
	}
	for _, it := range ifs {
		addrs, _ := it.Addrs()
		as := make([]string, 0, len(addrs))
		for _, a := range addrs {
			as = append(as, a.String())
		}
		r.log.Logf("[diag:ifaces/%s] #%d %q mtu=%d flags=%s mac=%s addrs=%s",
			stage, it.Index, it.Name, it.MTU, it.Flags, it.HardwareAddr, strings.Join(as, ","))
	}
}

// physicalIfaces returns up, non-loopback IPv4 addresses that are not ours
// (tun 172.19.0.0/30) and not fake-ip.
func physicalIfaces() []physIface {
	var out []physIface
	ifs, _ := net.Interfaces()
	for _, it := range ifs {
		if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := it.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil {
				continue
			}
			ip := ipn.IP.To4()
			if ip[0] == 172 && ip[1] == 19 || ip[0] == 198 && (ip[1] == 18 || ip[1] == 19) || ip[0] == 169 && ip[1] == 254 {
				continue
			}
			out = append(out, physIface{Name: it.Name, IP: ip})
		}
	}
	return out
}

// ---------------------------------------------------------------- config

var secretKeys = map[string]bool{
	"uuid": true, "password": true, "private_key": true, "pre_shared_key": true,
	"auth": true, "auth_str": true, "token": true, "public_key": false,
}

func (r *Runner) dumpConfig() {
	b, err := os.ReadFile(r.configPath)
	if err != nil {
		r.log.Logf("[diag:config] read %s: %v", r.configPath, err)
		return
	}
	var cfg interface{}
	if err := json.Unmarshal(b, &cfg); err != nil {
		r.log.Logf("[diag:config] parse: %v", err)
		return
	}
	redact(cfg)
	cfg = abridge(cfg)
	out, _ := json.Marshal(cfg)
	r.log.Logf("[diag:config] %s", out)
}

// abridgeOver is the longest list kept whole in the logged config. The line is
// cut at 8 KB, and the Russian zone's address list alone (core/ruzone) runs to
// thousands of entries: whole, it would push every rule after it off the line.
const abridgeOver = 32

// abridge shortens every long list to its first entries and a count of the rest.
func abridge(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, vv := range t {
			t[k] = abridge(vv)
		}
	case []interface{}:
		if len(t) > abridgeOver {
			return append(append([]interface{}{}, t[:4]...), fmt.Sprintf("… +%d", len(t)-4))
		}
		for i, vv := range t {
			t[i] = abridge(vv)
		}
	}
	return v
}

func redact(v interface{}) {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, vv := range t {
			if secretKeys[k] {
				if s, ok := vv.(string); ok && len(s) > 4 {
					t[k] = s[:4] + "…"
				}
				continue
			}
			redact(vv)
		}
	case []interface{}:
		for _, vv := range t {
			redact(vv)
		}
	}
}

// ---------------------------------------------------------------- clash api

func clashGet(path string, out interface{}) error {
	cl := http.Client{Timeout: 4 * time.Second}
	resp, err := cl.Get(clashBase + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s: %s", resp.Status, b)
	}
	return json.Unmarshal(b, out)
}

func (r *Runner) clashInfo() {
	var ver map[string]interface{}
	if err := clashGet("/version", &ver); err != nil {
		r.log.Logf("[diag:clash] /version error: %v", err)
		return
	}
	r.log.Logf("[diag:clash] version=%v", ver)
	var px struct {
		Proxies map[string]struct {
			Type string   `json:"type"`
			Now  string   `json:"now"`
			All  []string `json:"all"`
		} `json:"proxies"`
	}
	if err := clashGet("/proxies", &px); err == nil {
		for name, p := range px.Proxies {
			if p.Now != "" || len(p.All) > 0 {
				r.log.Logf("[diag:clash] group %q type=%s now=%q all=%v", name, p.Type, p.Now, p.All)
			}
		}
	}
}

func (r *Runner) proxyDelay() {
	for _, u := range []string{"http://cp.cloudflare.com/generate_204", "https://discord.com/api/v9/gateway"} {
		var res struct {
			Delay   int    `json:"delay"`
			Message string `json:"message"`
		}
		err := clashGet("/proxies/proxy/delay?timeout=5000&url="+u, &res)
		r.log.Logf("[diag:delay] via proxy %s → %dms msg=%q err=%v", u, res.Delay, res.Message, err)
	}
}

type clashConn struct {
	ID       string `json:"id"`
	Metadata struct {
		Network     string `json:"network"`
		Type        string `json:"type"`
		SourceIP    string `json:"sourceIP"`
		SourcePort  string `json:"sourcePort"`
		DestIP      string `json:"destinationIP"`
		DestPort    string `json:"destinationPort"`
		Host        string `json:"host"`
		ProcessPath string `json:"processPath"`
		Process     string `json:"process"`
	} `json:"metadata"`
	Upload      int64    `json:"upload"`
	Download    int64    `json:"download"`
	Start       string   `json:"start"`
	Chains      []string `json:"chains"`
	Rule        string   `json:"rule"`
	RulePayload string   `json:"rulePayload"`
}

// connections logs the live flows. everyFlow details all of them: a snapshot
// is one round an operator asked for, so a browser cannot flood the log, and it
// is the only way to see where a browser's TCP goes and whether it is answered.
func (r *Runner) connections(everyFlow bool) {
	var res struct {
		DownloadTotal int64       `json:"downloadTotal"`
		UploadTotal   int64       `json:"uploadTotal"`
		Connections   []clashConn `json:"connections"`
		Memory        int64       `json:"memory"`
	}
	if err := clashGet("/connections", &res); err != nil {
		r.log.Logf("[diag:conns] error: %v", err)
		return
	}
	listed := r.listedProcesses()
	seenListed := map[string]bool{}
	byProc := map[string]int{}
	udp := 0
	for _, c := range res.Connections {
		proc := c.Metadata.ProcessPath
		if proc == "" {
			proc = c.Metadata.Process
		}
		if i := strings.LastIndexAny(proc, `\/`); i >= 0 {
			proc = proc[i+1:]
		}
		if want := listed[strings.ToLower(proc)]; want != "" {
			seenListed[strings.ToLower(proc)] = true
			// process_name matches case-sensitively: a rule spelled
			// differently from the live binary silently never fires.
			if want != proc {
				r.log.Logf("[diag:proc] case mismatch: rule %q, process %q; rule will not match", want, proc)
			}
		}
		byProc[proc+"/"+c.Metadata.Network]++
		if c.Metadata.Network == "udp" {
			udp++
		}
		if everyFlow || detailedFlow(c.Metadata.Network, proc, c.Metadata.Host, listed) {
			r.log.Logf("[diag:conn] %s %s:%s → %s:%s dst=%s host=%q proc=%q chains=%v rule=%q(%s) up=%d down=%d start=%s",
				c.Metadata.Network, c.Metadata.SourceIP, c.Metadata.SourcePort,
				c.Metadata.DestIP, c.Metadata.DestPort, r.dest(c.Metadata.DestIP), c.Metadata.Host, proc,
				c.Chains, c.Rule, c.RulePayload, c.Upload, c.Download, c.Start)
		}
	}
	keys := make([]string, 0, len(byProc))
	for k := range byProc {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, byProc[k]))
	}
	if len(listed) > 0 {
		names := make([]string, 0, len(listed))
		for k, v := range listed {
			mark := "no conns"
			if seenListed[k] {
				mark = "active"
			}
			names = append(names, v+"="+mark)
		}
		sort.Strings(names)
		r.log.Logf("[diag:proc] listed: %s", strings.Join(names, " "))
	}
	r.log.Logf("[diag:conns] total=%d udp=%d up=%d down=%d mem=%d by_proc: %s",
		len(res.Connections), udp, res.UploadTotal, res.DownloadTotal, res.Memory, strings.Join(parts, " "))
}

// detailedFlow picks the flows the periodic rounds log in full: UDP, anything
// Discord-related and every process the user listed by name. TCP from other
// apps is only counted, otherwise a browser floods the log.
func detailedFlow(network, proc, host string, listed map[string]string) bool {
	if network == "udp" || listed[strings.ToLower(proc)] != "" {
		return true
	}
	return strings.Contains(strings.ToLower(proc+host), "discord")
}

// listedProcesses reads the process_name entries out of the live sing-box
// config, keyed by lower case, so connections() can log every flow of a
// process the user routed by name — the first thing to check when "the
// anti-cheat still goes through the wrong proxy".
func (r *Runner) listedProcesses() map[string]string {
	out := map[string]string{}
	raw, err := os.ReadFile(r.configPath)
	if err != nil {
		return out
	}
	var cfg struct {
		Route struct {
			Rules []struct {
				ProcessName []string `json:"process_name"`
			} `json:"rules"`
		} `json:"route"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return out
	}
	for _, rule := range cfg.Route.Rules {
		for _, n := range rule.ProcessName {
			out[strings.ToLower(n)] = n
		}
	}
	return out
}

// ---------------------------------------------------------------- stun

func (r *Runner) resolveStun() {
	var addrs []string
	voice := ""
	for _, t := range stunTargets {
		host, port, _ := net.SplitHostPort(t)
		ips, err := net.LookupIP(host)
		if err != nil {
			r.log.Logf("[diag:stun] resolve %s: %v", host, err)
			continue
		}
		for _, ip := range ips {
			if ip.To4() != nil {
				addrs = append(addrs, net.JoinHostPort(ip.String(), port))
				if t == voiceTarget {
					voice = net.JoinHostPort(ip.String(), port)
				}
				r.log.Logf("[diag:stun] %s → %s", t, ip)
				break
			}
		}
	}
	r.mu.Lock()
	r.stunAddr = addrs
	if voice != "" {
		r.voiceAddr = voice
	}
	r.mu.Unlock()
}

// stunList falls back to a literal Google STUN IP when Baseline has not
// resolved names yet (DNS inside the tunnel returns fake-ip).
func (r *Runner) stunList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.stunAddr) == 0 {
		return []string{"74.125.250.129:19302"}
	}
	return r.stunAddr
}

func (r *Runner) stunRound(label string) {
	for _, a := range r.stunList() {
		r.log.Logf("[diag:stun/%s] %s %s", label, a, stunSeries(nil, a))
	}
}

func (r *Runner) stunBound(pi physIface) {
	for _, a := range r.stunList() {
		r.log.Logf("[diag:stun/bound %s %s] %s %s", pi.Name, pi.IP, a, stunSeries(pi.IP, a))
	}
}

// stunSeries sends 10 binding requests and reports RTT stats plus the
// mapped (public) address the server saw.
func stunSeries(local net.IP, addr string) string {
	raddr, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return "resolve error: " + err.Error()
	}
	var laddr *net.UDPAddr
	if local != nil {
		laddr = &net.UDPAddr{IP: local}
	}
	conn, err := net.DialUDP("udp4", laddr, raddr)
	if err != nil {
		return "dial error: " + err.Error()
	}
	defer conn.Close()
	var rtts []float64
	lost := 0
	mapped := ""
	buf := make([]byte, 1500)
	for i := 0; i < 10; i++ {
		req := make([]byte, 20)
		binary.BigEndian.PutUint16(req[0:], 0x0001)
		binary.BigEndian.PutUint32(req[4:], 0x2112A442)
		_, _ = rand.Read(req[8:20])
		t := time.Now()
		if _, err := conn.Write(req); err != nil {
			return "write error: " + err.Error()
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		got := false
		for {
			n, err := conn.Read(buf)
			if err != nil {
				break
			}
			if n >= 20 && string(buf[8:20]) == string(req[8:20]) {
				rtts = append(rtts, float64(time.Since(t).Microseconds())/1000)
				if m := parseMapped(buf[:n]); m != "" {
					mapped = m
				}
				got = true
				break
			}
		}
		if !got {
			lost++
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(rtts) == 0 {
		return fmt.Sprintf("ALL LOST (%d/10)", lost)
	}
	sort.Float64s(rtts)
	return fmt.Sprintf("ok=%d lost=%d min=%.0fms med=%.0fms max=%.0fms public=%s local=%s",
		len(rtts), lost, rtts[0], rtts[len(rtts)/2], rtts[len(rtts)-1], mapped, conn.LocalAddr())
}

// parseMapped extracts XOR-MAPPED-ADDRESS (0x0020) or MAPPED-ADDRESS (0x0001).
func parseMapped(b []byte) string {
	if len(b) < 20 {
		return ""
	}
	l := int(binary.BigEndian.Uint16(b[2:4]))
	attrs := b[20:]
	if len(attrs) > l {
		attrs = attrs[:l]
	}
	for len(attrs) >= 4 {
		typ := binary.BigEndian.Uint16(attrs[0:2])
		alen := int(binary.BigEndian.Uint16(attrs[2:4]))
		if 4+alen > len(attrs) {
			break
		}
		v := attrs[4 : 4+alen]
		if (typ == 0x0020 || typ == 0x0001) && alen >= 8 && v[1] == 0x01 {
			port := binary.BigEndian.Uint16(v[2:4])
			ip := net.IP(append([]byte(nil), v[4:8]...))
			if typ == 0x0020 {
				port ^= 0x2112
				for i := range ip {
					ip[i] ^= []byte{0x21, 0x12, 0xA4, 0x42}[i]
				}
			}
			return fmt.Sprintf("%s:%d", ip, port)
		}
		pad := (alen + 3) &^ 3
		if 4+pad > len(attrs) {
			break
		}
		attrs = attrs[4+pad:]
	}
	return ""
}

// ---------------------------------------------------------------- commands

type command struct {
	name string
	args []string
}

func runCommands(log Logger, stage string, cmds []command) {
	for _, c := range cmds {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, c.name, c.args...)
		hideWindow(cmd)
		out, err := cmd.CombinedOutput()
		cancel()
		label := c.args[len(c.args)-1]
		label = strings.TrimPrefix(label, "chcp 65001>nul & ")
		if i := strings.Index(label, "$ProgressPreference='SilentlyContinue'; "); i >= 0 {
			label = label[i+len("$ProgressPreference='SilentlyContinue'; "):]
		}
		if len(label) > 50 {
			label = label[:50] + "…"
		}
		tag := fmt.Sprintf("[diag:%s %s]", stage, label)
		if err != nil {
			log.Logf("%s error: %v", tag, err)
		}
		for _, ln := range strings.Split(decodeOutput(out), "\n") {
			ln = strings.TrimRight(ln, "\r ")
			if strings.TrimSpace(ln) == "" {
				continue
			}
			log.Logf("%s %s", tag, ln)
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
