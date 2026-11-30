package diag

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// A tester's machine wakes from sleep with the app still running, and for
// minutes nothing goes through the tunnel: every TLS handshake to our entries is
// reset, while Russian sites answer straight away (vitya-001, 29 and 30.11). The
// tester gives up within two or three minutes and switches the VPN off, so the
// log holds only the resets and never what cut them or how long it lasted.
//
// The round below is that evidence, taken on its own: once a minute after the
// machine wakes, and once after a start that finds the profile dead, until the
// profile answers or wakeRounds pass. Each round says, from the physical card
// past the tunnel, whether bare TCP to every entry opens, whether a TLS
// handshake to it completes, and the same for a foreign site and a Russian one,
// next to a request through the profile. Bare TCP open and TLS cut is the
// network reading the hello; TCP cut as well is something on the path or on
// the machine; everything alive and the profile dead is our side.
const (
	wakeTick     = 10 * time.Second
	wakeGap      = time.Minute // wall time past one tick that means the machine slept
	wakeEvery    = time.Minute
	wakeRounds   = 15
	wakeTLSWait  = 5 * time.Second
	wakePingWait = 3500 // ms, under clashGet's own deadline
)

// wakeForeign is a foreign TLS site reached by address, so no lookup goes
// through the tunnel's DNS: Cloudflare's resolver answers TLS on 443.
var wakeForeign = wakeSite{Label: "foreign", Addr: "1.1.1.1:443", SNI: "one.one.one.one"}

// wakeNamed are sites looked up at round time: our own update host (its TLS
// failed straight from the machine on 30.11) and a Russian control.
var wakeNamed = []wakeSite{
	{Label: "hub", SNI: "update.hikkari.net"},
	{Label: "ru", SNI: "ya.ru"},
}

type wakeSite struct {
	Label string
	Addr  string
	SNI   string
}

// wakeEntry is one entry of a Hikkari profile with the name its TLS carries.
type wakeEntry struct {
	Tag   string
	Index int // 0 the profile's server, then its further entries
	Addr  string
	SNI   string
}

// wakeState is the episode in progress, guarded by Runner.mu.
type wakeState struct {
	reason string
	slept  time.Duration
	round  int
	next   chan struct{} // a new trigger while a round runs
}

// watchWake notices the machine waking and starts an episode. It lives as
// long as the session's loop.
func (r *Runner) watchWake(ctx context.Context) {
	t := time.NewTicker(wakeTick)
	defer t.Stop()
	last := time.Now().Round(0) // wall clock only: the monotonic one may stop in sleep
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now().Round(0)
		gap := now.Sub(last)
		last = now
		if gap > wakeTick+wakeGap {
			r.startWake(ctx, "wake", gap)
		}
	}
}

// startWake begins an episode, or restarts the count of one in progress.
func (r *Runner) startWake(ctx context.Context, reason string, slept time.Duration) {
	r.mu.Lock()
	allowed := r.reachAllowed
	r.mu.Unlock()
	if allowed == nil || !allowed() {
		return
	}
	r.mu.Lock()
	if r.wake != nil {
		r.wake.reason, r.wake.slept, r.wake.round = reason, slept, 0
		select {
		case r.wake.next <- struct{}{}:
		default:
		}
		r.mu.Unlock()
		return
	}
	w := &wakeState{reason: reason, slept: slept, next: make(chan struct{}, 1)}
	r.wake = w
	r.mu.Unlock()
	go r.wakeEpisode(ctx, w)
}

func (r *Runner) wakeEpisode(ctx context.Context, w *wakeState) {
	defer func() {
		r.mu.Lock()
		r.wake = nil
		r.mu.Unlock()
	}()
	for {
		r.mu.Lock()
		w.round++
		round, reason, slept := w.round, w.reason, w.slept
		r.mu.Unlock()
		alive := r.wakeRound(ctx, reason, slept, round)
		switch {
		case ctx.Err() != nil:
			return
		case alive:
			r.log.Logf("[diag:wake] end reason=%s rounds=%d verdict=alive", reason, round)
			return
		case round >= wakeRounds:
			r.log.Logf("[diag:wake] end reason=%s rounds=%d verdict=still-dead", reason, round)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-w.next:
		case <-time.After(wakeEvery):
		}
	}
}

// wakeRound takes one look and says whether the profile answered. A start
// that finds the profile alive is one short line: the full round is for a
// machine that just woke, or for a dead profile.
func (r *Runner) wakeRound(ctx context.Context, reason string, slept time.Duration, round int) bool {
	ping, alive := wakePing()
	if reason == "start" && round == 1 && alive {
		r.log.Logf("[diag:wake] start profile=%s", ping)
		return true
	}
	head := fmt.Sprintf("[diag:wake] round=%d reason=%s", round, reason)
	if reason == "wake" {
		head += " slept=" + slept.Round(time.Second).String()
	}
	r.log.Logf("%s profile=%s", head, ping)
	if round == 1 {
		r.connections(false)
	}
	// Only on Windows does a socket bound to the card leave past the TUN (see
	// reachRound): elsewhere the round would measure the tunnel itself.
	if runtime.GOOS != "windows" {
		r.log.Logf("[diag:wake] card=none (%s)", runtime.GOOS)
		return alive
	}
	ifaces := physicalIfaces()
	if len(ifaces) == 0 {
		r.log.Logf("[diag:wake] card=none (no physical interface)")
		return alive
	}
	var entries []wakeEntry
	if config, err := os.ReadFile(r.configPath); err != nil {
		r.log.Logf("[diag:wake] config: %v", err)
	} else if entries, err = wakeEntries(config); err != nil {
		r.log.Logf("[diag:wake] config: %v", err)
	}
	for _, pi := range ifaces {
		if ctx.Err() != nil {
			return alive
		}
		r.log.Logf("[diag:wake] %s", wakeSiteLine(ctx, pi, wakeForeign))
		for _, s := range wakeNamed {
			r.log.Logf("[diag:wake] %s", wakeSiteLine(ctx, pi, s))
		}
		for _, e := range entries {
			if ctx.Err() != nil {
				return alive
			}
			r.log.Logf("[diag:wake] %s", wakeEntryLine(ctx, pi, e))
		}
	}
	return alive
}

// wakePing asks the core for one request through the selected profile.
func wakePing() (string, bool) {
	var res struct {
		Delay int `json:"delay"`
	}
	path := fmt.Sprintf("/proxies/proxy/delay?timeout=%d&url=%s", wakePingWait, reachDelayURL)
	if err := clashGet(path, &res); err != nil {
		return "fail(" + wakeErr(err) + ")", false
	}
	return strconv.Itoa(res.Delay) + "ms", res.Delay > 0
}

// wakeErr shortens a core error for a log line: its last clause.
func wakeErr(err error) string {
	s := err.Error()
	if i := strings.LastIndex(s, ": "); i >= 0 {
		s = s[i+2:]
	}
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

// wakeSiteLine checks a site from the card: bare TCP flows, then one TLS
// handshake.
func wakeSiteLine(ctx context.Context, pi physIface, s wakeSite) string {
	line := fmt.Sprintf("%s iface=%s", s.Label, pi.Name)
	addr := s.Addr
	if addr == "" {
		ip, why := wakeLookup(ctx, s.SNI)
		if ip == nil {
			return line + " dns=" + why
		}
		addr = net.JoinHostPort(ip.String(), "443")
	}
	host, _, _ := net.SplitHostPort(addr)
	line += " net=" + netOf(net.ParseIP(host))
	return line + " " + wakeProbe(ctx, pi.IP, addr, s.SNI)
}

// wakeEntryLine checks one entry of a Hikkari profile, by number, never by
// address: entry 0 is the profile's server.
func wakeEntryLine(ctx context.Context, pi physIface, e wakeEntry) string {
	host, _, _ := net.SplitHostPort(e.Addr)
	line := fmt.Sprintf("entry %s.%d iface=%s net=%s", e.Tag, e.Index, pi.Name, netOf(net.ParseIP(host)))
	return line + " " + wakeProbe(ctx, pi.IP, e.Addr, e.SNI)
}

// wakeProbe is the pair every line carries: how many of the bare flows
// opened, and how one handshake with the given name ended.
func wakeProbe(ctx context.Context, local net.IP, addr, sni string) string {
	through, med := countFlows(ctx, local, addr)
	return fmt.Sprintf("tcp=%d/%d med=%s tls=%s", through, reachFlows, med, wakeTLS(ctx, local, addr, sni))
}

// wakeTLS completes one TLS handshake and closes it, nothing sent after. The
// certificate is not checked: the question is whether the handshake gets
// through, not whom it reaches. "tcp-<kind>" when the connection itself failed.
func wakeTLS(ctx context.Context, local net.IP, addr, sni string) string {
	ctx, cancel := context.WithTimeout(ctx, wakeTLSWait)
	defer cancel()
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: local}}
	start := time.Now()
	raw, err := d.DialContext(ctx, "tcp4", addr)
	if err != nil {
		return "tcp-" + classify(err)
	}
	defer raw.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = raw.SetDeadline(deadline)
	}
	c := tls.Client(raw, &tls.Config{ServerName: sni, InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}})
	if err := c.HandshakeContext(ctx); err != nil {
		return classify(err)
	}
	return fmt.Sprintf("ok(%dms)", time.Since(start).Milliseconds())
}

// wakeLookup resolves a name for a round. The answer may come through the
// tunnel's DNS: an address from its fake range is no address to dial.
func wakeLookup(ctx context.Context, name string) (net.IP, string) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", name)
	if err != nil {
		return nil, classify(err)
	}
	for _, ip := range ips {
		if ip4 := ip.To4(); ip4 != nil && !(ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19)) {
			return ip4, ""
		}
	}
	return nil, "fakeip"
}

// wakeEntries lists every entry of the Hikkari profiles in a sing-box config
// with the TLS name the profile uses. Entries given by name are left out: a
// lookup at round time goes through the tunnel's DNS.
func wakeEntries(config []byte) ([]wakeEntry, error) {
	targets, err := reachTargets(config)
	if err != nil {
		return nil, err
	}
	names, err := tlsNames(config)
	if err != nil {
		return nil, err
	}
	var out []wakeEntry
	seen := map[string]bool{}
	for _, t := range targets {
		if t.Type != "hikkari" || t.Port == 0 {
			continue
		}
		addrs := append([]string{net.JoinHostPort(t.Host, strconv.Itoa(t.Port))}, t.Entries...)
		for i, a := range addrs {
			host, _, err := net.SplitHostPort(a)
			if err != nil || net.ParseIP(host) == nil {
				continue
			}
			// Profiles of one cascade share entries; one look per address and name.
			key := a + "|" + names[t.Tag]
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, wakeEntry{Tag: t.Tag, Index: i, Addr: a, SNI: names[t.Tag]})
		}
	}
	return out, nil
}

// tlsNames maps a profile's tag to its TLS server name.
func tlsNames(config []byte) (map[string]string, error) {
	var cfg struct {
		Outbounds []struct {
			Tag string `json:"tag"`
			TLS struct {
				ServerName string `json:"server_name"`
			} `json:"tls"`
		} `json:"outbounds"`
	}
	if err := json.Unmarshal(config, &cfg); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, o := range cfg.Outbounds {
		out[o.Tag] = o.TLS.ServerName
	}
	return out, nil
}
