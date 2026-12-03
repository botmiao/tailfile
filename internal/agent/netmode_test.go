package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

func TestNetDefaultAndLegacyAutoSelectSystem(t *testing.T) {
	f := &fakeLocalAPI{st: runningStatus("100.64.0.8", "fd7a:115c:a1e0::8")}
	lc, done := f.client(t)
	defer done()
	for _, mode := range []string{"", "system", "auto"} {
		choice, err := chooseNetMode(context.Background(), mode, statusProbe(lc))
		if err != nil {
			t.Fatalf("mode %q: %v", mode, err)
		}
		if choice.Mode != netSystem {
			t.Fatalf("mode %q selected %s why %s", mode, choice.Mode, choice.Why)
		}
		if !strings.Contains(choice.Why, "100.64.0.8") {
			t.Fatalf("mode %q why %q", mode, choice.Why)
		}
		if choice.Client == nil {
			t.Fatalf("mode %q missing local client", mode)
		}
	}
}

func TestNetDefaultAndAutoNeverFallBackToTsnet(t *testing.T) {
	for _, mode := range []string{"", "system", "auto"} {
		_, err := chooseNetMode(context.Background(), mode, func(context.Context) (*ipnstate.Status, *local.Client, error) {
			return nil, nil, os.ErrNotExist
		})
		if err == nil || !strings.Contains(err.Error(), "tailscaled") {
			t.Fatalf("mode %q without tailscaled: got err=%v", mode, err)
		}

		stopped := runningStatus("100.64.0.1")
		stopped.BackendState = "Stopped"
		_, err = chooseNetMode(context.Background(), mode, func(context.Context) (*ipnstate.Status, *local.Client, error) {
			return stopped, &local.Client{}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "Stopped") {
			t.Fatalf("mode %q when Stopped: got err=%v", mode, err)
		}
	}

	choice, err := chooseNetMode(context.Background(), "tsnet", func(context.Context) (*ipnstate.Status, *local.Client, error) {
		t.Fatal("explicit tsnet mode must not probe tailscaled")
		return nil, nil, nil
	})
	if tsnetBuiltIn {
		if err != nil || choice.Mode != netTsnet {
			t.Fatalf("%+v %v", choice, err)
		}
	} else {
		if !errors.Is(err, ErrTsnetUnsupported) {
			t.Fatalf("got choice=%+v err=%v, want ErrTsnetUnsupported", choice, err)
		}
	}
}

func TestStartTsnetRespectsBuildTag(t *testing.T) {
	if tsnetBuiltIn {
		t.Skip("tsnet tag enabled")
	}
	if _, err := startTsnet(Config{}); !errors.Is(err, ErrTsnetUnsupported) {
		t.Fatalf("got err=%v, want ErrTsnetUnsupported", err)
	}
}

func TestNetSystemRequiresRunningTailscaled(t *testing.T) {
	_, err := chooseNetMode(context.Background(), "system", func(context.Context) (*ipnstate.Status, *local.Client, error) {
		st := runningStatus("100.64.0.1")
		st.BackendState = "NeedsLogin"
		return st, &local.Client{}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "NeedsLogin") {
		t.Fatalf("got %v", err)
	}

	_, err = chooseNetMode(context.Background(), "nope", func(context.Context) (*ipnstate.Status, *local.Client, error) {
		t.Fatal("invalid mode must not probe")
		return nil, nil, nil
	})
	if err == nil || !strings.Contains(err.Error(), "system or tsnet") {
		t.Fatalf("got %v", err)
	}
}

func TestNetSystemPermissionError(t *testing.T) {
	probe := func(context.Context) (*ipnstate.Status, *local.Client, error) {
		return nil, nil, os.ErrPermission
	}
	for _, mode := range []string{"system", "auto"} {
		_, err := chooseNetMode(context.Background(), mode, probe)
		if err == nil || (!isLocalAPIPermission(err) && !strings.Contains(strings.ToLower(err.Error()), "permission")) {
			t.Fatalf("mode %q: %v", mode, err)
		}
		if !strings.Contains(err.Error(), "sudo tailscale set --operator=$USER") && !strings.Contains(err.Error(), "LocalAPI") {
			t.Fatalf("mode %q hint missing: %v", mode, err)
		}
	}
}

func TestSystemWhoIsAuth(t *testing.T) {
	parent := t.TempDir()
	sub := filepath.Join(parent, "a")
	sib := filepath.Join(parent, "b")
	if err := os.MkdirAll(sub, 0o755); err != nil || os.MkdirAll(sib, 0o755) != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "f.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	grantBytes, err := json.Marshal(map[string][]string{"read": {sub}})
	if err != nil {
		t.Fatal(err)
	}
	grant := tailcfg.RawMessage(grantBytes)
	f := &fakeLocalAPI{st: runningStatus("100.64.0.1")}
	f.who = map[string]*apitype.WhoIsResponse{
		"100.90.0.2:9": whoIs("ada@example.com", "ada", nil),
		"100.90.0.3:9": whoIs("bob@example.com", "bob", tailcfg.PeerCapMap{
			tailcfg.PeerCapability(TailfileCap): []tailcfg.RawMessage{grant},
		}),
	}
	lc, done := f.client(t)
	defer done()

	s := newServer("n", netSystem, "ada@example.com", Roots{Read: []string{parent}}, 1024)
	s.whois = whoIsFunc(lc)
	ts := httptest.NewServer(s.TailnetHandler())
	defer ts.Close()

	code := func(remote, path string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/v1/fs/list?path="+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "100.64.0.1:8644"
		req.RemoteAddr = remote
		rr := httptest.NewRecorder()
		s.TailnetHandler().ServeHTTP(rr, req)
		return rr.Code
	}
	if code("100.90.0.2:9", sib) != 200 {
		t.Fatal("same user should keep the configured roots")
	}
	if code("100.90.0.3:9", sub) != 200 {
		t.Fatal("grant should allow the other user inside the granted root")
	}
	if code("100.90.0.3:9", sib) != 403 {
		t.Fatalf("grant should hide the sibling, got %d", code("100.90.0.3:9", sib))
	}
	if code("100.90.0.9:1", sub) != 401 {
		t.Fatal("unknown peer should be unauthenticated")
	}
}

func TestTailListenAddrsRejectsNonTailscale(t *testing.T) {
	for _, raw := range []string{"0.0.0.0", "127.0.0.1", "::", "8.8.8.8", "192.168.1.1", "fd00::1"} {
		_, err := tailListenAddrs([]netip.Addr{netip.MustParseAddr(raw)}, 8644)
		if err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	got, err := tailListenAddrs([]netip.Addr{
		netip.MustParseAddr("100.64.0.1"),
		netip.MustParseAddr("100.127.255.2"),
		netip.MustParseAddr("fd7a:115c:a1e0::1"),
	}, 8644)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"100.64.0.1:8644", "100.127.255.2:8644", "[fd7a:115c:a1e0::1]:8644"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v", got)
	}
	if _, err := selfTailscaleIPs(&ipnstate.Status{Self: &ipnstate.PeerStatus{
		TailscaleIPs: []netip.Addr{netip.MustParseAddr("0.0.0.0")},
	}}); err == nil {
		t.Fatal("status with 0.0.0.0 should be refused")
	}
}

func TestSystemRebindOnIPChange(t *testing.T) {
	f := &fakeLocalAPI{st: runningStatus("100.64.0.1")}
	lc, done := f.client(t)
	defer done()

	var mu sync.Mutex
	var got [][]string
	b := &systemBackend{
		lc:   lc,
		port: 8644,
		poll: 15 * time.Millisecond,
		listen: func(addrs []string) error {
			for _, addr := range addrs {
				host, _, err := net.SplitHostPort(addr)
				if err != nil {
					return err
				}
				ip, err := netip.ParseAddr(host)
				if err != nil || !isTailscaleAddr(ip) || ip.IsUnspecified() {
					t.Errorf("non-tailscale bind %s", addr)
				}
			}
			mu.Lock()
			got = append(got, append([]string(nil), addrs...))
			n := len(got)
			mu.Unlock()
			if n == 1 {
				f.setIPs("100.64.0.2", "fd7a:115c:a1e0::2")
			}
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- b.Serve(ctx, http.NewServeMux()) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not return")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) < 2 {
		t.Fatalf("binds %v", got)
	}
	if got[0][0] != "100.64.0.1:8644" {
		t.Fatalf("first bind %v", got[0])
	}
	joined := strings.Join(got[1], ",")
	if !strings.Contains(joined, "100.64.0.2:8644") || !strings.Contains(joined, "[fd7a:115c:a1e0::2]:8644") {
		t.Fatalf("rebind %v", got[1])
	}
	for _, batch := range got {
		for _, addr := range batch {
			if strings.HasPrefix(addr, "0.0.0.0") || strings.HasPrefix(addr, ":") {
				t.Fatalf("wildcard bind %s", addr)
			}
		}
	}
}

func TestProbeSystemTailscaledReturns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _, _ = probeSystemTailscaled(ctx)
	if ctx.Err() != nil {
		t.Fatal("probe hung")
	}
}

type fakeLocalAPI struct {
	mu            sync.Mutex
	st            *ipnstate.Status
	who           map[string]*apitype.WhoIsResponse
	perm          bool
	statusCalls   int
	statusQueries []string
	watchEnabled  bool
	watchCh       chan ipn.Notify
}

func (f *fakeLocalAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	perm := f.perm
	watchEnabled := f.watchEnabled
	watchCh := f.watchCh
	f.mu.Unlock()

	if perm {
		http.Error(w, "permission denied", http.StatusForbidden)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/localapi/v0/watch-ipn-bus") {
		if !watchEnabled {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		initialState := ipn.Running
		enc := json.NewEncoder(w)
		_ = enc.Encode(ipn.Notify{State: &initialState})
		if flusher != nil {
			flusher.Flush()
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case n, ok := <-watchCh:
				if !ok {
					return
				}
				if err := enc.Encode(n); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasPrefix(r.URL.Path, "/localapi/v0/status"):
		f.statusCalls++
		f.statusQueries = append(f.statusQueries, r.URL.RawQuery)
		if err := json.NewEncoder(w).Encode(f.st); err != nil {
			http.Error(w, err.Error(), 500)
		}
	case strings.HasPrefix(r.URL.Path, "/localapi/v0/whois"):
		who := f.who[r.URL.Query().Get("addr")]
		if who == nil {
			http.NotFound(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(who); err != nil {
			http.Error(w, err.Error(), 500)
		}
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeLocalAPI) statusCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statusCalls
}

func (f *fakeLocalAPI) queries() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.statusQueries...)
}

func (f *fakeLocalAPI) client(t *testing.T) (*local.Client, func()) {
	t.Helper()
	ts := httptest.NewServer(f)
	lc := &local.Client{
		OmitAuth: true,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", ts.Listener.Addr().String())
		},
	}
	return lc, ts.Close
}

func (f *fakeLocalAPI) setIPs(raw ...string) {
	ips := make([]netip.Addr, len(raw))
	for i, s := range raw {
		ips[i] = netip.MustParseAddr(s)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.st.Self.TailscaleIPs = ips
}

func statusProbe(lc *local.Client) systemProbe {
	return func(ctx context.Context) (*ipnstate.Status, *local.Client, error) {
		st, err := lc.Status(ctx)
		return st, lc, err
	}
}

func runningStatus(ips ...string) *ipnstate.Status {
	addrs := make([]netip.Addr, len(ips))
	for i, s := range ips {
		addrs[i] = netip.MustParseAddr(s)
	}
	uid := tailcfg.UserID(1)
	return &ipnstate.Status{
		BackendState: ipn.Running.String(),
		Self: &ipnstate.PeerStatus{
			ID:           "self",
			HostName:     "laptop",
			DNSName:      "laptop.tailnet.ts.net.",
			UserID:       uid,
			Online:       true,
			TailscaleIPs: addrs,
		},
		User: map[tailcfg.UserID]tailcfg.UserProfile{
			uid: {ID: uid, LoginName: "ada@example.com"},
		},
	}
}

func whoIs(login, name string, caps tailcfg.PeerCapMap) *apitype.WhoIsResponse {
	return &apitype.WhoIsResponse{
		Node: &tailcfg.Node{
			Name:         name + ".tailnet.ts.net.",
			ComputedName: name,
			StableID:     tailcfg.StableNodeID(name),
		},
		UserProfile: &tailcfg.UserProfile{ID: 2, LoginName: login},
		CapMap:      caps,
	}
}

func TestSystemNodeListFromStatus(t *testing.T) {
	f := &fakeLocalAPI{st: runningStatus("100.64.0.1")}
	lc, done := f.client(t)
	defer done()
	s := newServer("laptop", netSystem, "ada@example.com", Roots{}, 1024)
	r := &tsResolver{lc: lc, srv: s, port: 8644, http: directHTTPClient()}
	nodes, err := r.Nodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || !nodes[0].Self || nodes[0].Name != "laptop" {
		t.Fatalf("%+v", nodes)
	}
	if len(nodes[0].Addrs) != 1 || nodes[0].Addrs[0] != "100.64.0.1" {
		t.Fatalf("addrs %+v", nodes[0])
	}
	if nodes[0].AgentURL != "http://100.64.0.1:8644" {
		t.Fatalf("url %s", nodes[0].AgentURL)
	}
}

func TestSystemServeUsesIPNBusWithoutPolling(t *testing.T) {
	watchCh := make(chan ipn.Notify, 4)
	f := &fakeLocalAPI{
		st:           runningStatus("100.64.0.1"),
		watchEnabled: true,
		watchCh:      watchCh,
	}
	lc, done := f.client(t)
	defer done()

	var mu sync.Mutex
	var got [][]string
	b := &systemBackend{
		lc:       lc,
		port:     8644,
		retryMin: 15 * time.Millisecond,
		listen: func(addrs []string) error {
			mu.Lock()
			got = append(got, append([]string(nil), addrs...))
			mu.Unlock()
			return nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- b.Serve(ctx, http.NewServeMux()) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(got) == 0 {
		t.Fatal("initial bind never happened")
	}

	// Idle wait: IPN bus mode must not periodically poll /localapi/v0/status.
	callsBeforeIdle := f.statusCallCount()
	time.Sleep(80 * time.Millisecond)
	if callsAfterIdle := f.statusCallCount(); callsAfterIdle != callsBeforeIdle {
		t.Fatalf("expected 0 periodic status polls in WatchIPNBus mode: before=%d after=%d", callsBeforeIdle, callsAfterIdle)
	}

	// Push SelfChange over IPN bus -> immediate rebind.
	f.setIPs("100.64.0.2")
	watchCh <- ipn.Notify{SelfChange: &tailcfg.Node{ID: 1}}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) < 2 || got[1][0] != "100.64.0.2:8644" {
		t.Fatalf("expected SelfChange rebind to 100.64.0.2:8644, got %v", got)
	}
	for _, q := range f.queries() {
		if q != "peers=false" {
			t.Fatalf("expected StatusWithoutPeers query peers=false, got %q", q)
		}
	}
}

func TestSystemServeIPNBusFallbackUsesStatusWithoutPeers(t *testing.T) {
	f := &fakeLocalAPI{st: runningStatus("100.64.0.1")}
	lc, done := f.client(t)
	defer done()

	var mu sync.Mutex
	var got [][]string
	b := &systemBackend{
		lc:       lc,
		port:     8644,
		retryMin: 15 * time.Millisecond,
		listen: func(addrs []string) error {
			mu.Lock()
			got = append(got, append([]string(nil), addrs...))
			n := len(got)
			mu.Unlock()
			if n == 1 {
				f.setIPs("100.64.0.9")
			}
			return nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- b.Serve(ctx, http.NewServeMux()) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) < 2 || got[1][0] != "100.64.0.9:8644" {
		t.Fatalf("fallback rebind failed: %v", got)
	}
	for _, q := range f.queries() {
		if q != "peers=false" {
			t.Fatalf("expected StatusWithoutPeers query peers=false, got %q", q)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestSystemResolverSkipsOfflinePeersAndStaggersPrimes(t *testing.T) {
	st := runningStatus("100.64.0.1")
	st.Peer = map[key.NodePublic]*ipnstate.PeerStatus{
		key.NewNode().Public(): {
			ID:           "n1",
			HostName:     "peer-a",
			DNSName:      "peer-a.tailnet.ts.net.",
			Online:       true,
			TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.2")},
		},
		key.NewNode().Public(): {
			ID:           "n2",
			HostName:     "peer-b",
			DNSName:      "peer-b.tailnet.ts.net.",
			Online:       true,
			TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.3")},
		},
		key.NewNode().Public(): {
			ID:           "n3",
			HostName:     "gamma",
			DNSName:      "gamma.tailnet.ts.net.",
			Online:       false,
			TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.4")},
		},
	}
	f := &fakeLocalAPI{st: st}
	lc, done := f.client(t)
	defer done()

	var probeMu sync.Mutex
	healthCounts := map[string]int{}
	peerClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/v1/health" {
				probeMu.Lock()
				healthCounts[r.URL.Host]++
				probeMu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				}, nil
			}
			if r.URL.Path == "/v1/info" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewBufferString(`{"readOnly":false,"readRoots":["/srv"]}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}),
	}

	s := newServer("laptop", netSystem, "ada@example.com", Roots{}, 1024)
	r := &tsResolver{
		lc:       lc,
		srv:      s,
		port:     8644,
		http:     peerClient,
		ttl:      20 * time.Millisecond,
		peerTTLs: []time.Duration{55 * time.Millisecond, 250 * time.Millisecond},
	}

	// Find which peer lands in bucket 0 (55ms) vs bucket 1 (250ms), or ensure they differ;
	// if they hash to the same bucket in 2-slot array, test still checks offline skip + cache + refresh.
	nodes, err := r.Nodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 4 {
		t.Fatalf("got %d nodes, want 4", len(nodes))
	}
	probeMu.Lock()
	if healthCounts["100.64.0.4:8644"] != 0 {
		t.Fatalf("offline peer 100.64.0.4 should never be probed, got %d", healthCounts["100.64.0.4:8644"])
	}
	if healthCounts["100.64.0.2:8644"] != 1 || healthCounts["100.64.0.3:8644"] != 1 {
		t.Fatalf("expected 1 probe per online peer, got %+v", healthCounts)
	}
	probeMu.Unlock()

	// Immediate repeat within ttl=20ms hits cache completely.
	if _, err := r.Nodes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.statusCallCount() != 1 {
		t.Fatalf("expected cached Nodes to avoid tailscaled Status, got %d calls", f.statusCallCount())
	}

	// After 25ms (> 20ms status ttl, < 55ms peer TTL): status refreshes, peer probes stay cached.
	time.Sleep(25 * time.Millisecond)
	if _, err := r.Nodes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.statusCallCount() != 2 {
		t.Fatalf("expected status refresh after ttl, got %d", f.statusCallCount())
	}
	probeMu.Lock()
	if healthCounts["100.64.0.2:8644"] != 1 || healthCounts["100.64.0.3:8644"] != 1 {
		t.Fatalf("expected peer probes to remain cached before peer TTL, got %+v", healthCounts)
	}
	probeMu.Unlock()

	// RefreshNodes forces immediate re-probe of all online peers regardless of TTL.
	if _, err := r.RefreshNodes(context.Background()); err != nil {
		t.Fatal(err)
	}
	probeMu.Lock()
	if healthCounts["100.64.0.2:8644"] != 2 || healthCounts["100.64.0.3:8644"] != 2 || healthCounts["100.64.0.4:8644"] != 0 {
		t.Fatalf("expected RefreshNodes to probe online peers only, got %+v", healthCounts)
	}
	probeMu.Unlock()

	// Staggered prime expiry: ensure peers in different buckets expire independently.
	if peerBucket("peer-a.tailnet.ts.net.", 2) == peerBucket("peer-b.tailnet.ts.net.", 2) {
		t.Fatal("test fixture peer names must map to distinct stagger buckets")
	}
	var shortHost, longHost string
	if peerBucket("peer-a.tailnet.ts.net.", 2) == 0 {
		shortHost, longHost = "100.64.0.2:8644", "100.64.0.3:8644"
	} else {
		shortHost, longHost = "100.64.0.3:8644", "100.64.0.2:8644"
	}
	time.Sleep(60 * time.Millisecond) // > 55ms short bucket, < 250ms long bucket
	if _, err := r.Nodes(context.Background()); err != nil {
		t.Fatal(err)
	}
	probeMu.Lock()
	shortCount, longCount := healthCounts[shortHost], healthCounts[longHost]
	probeMu.Unlock()
	if shortCount != 3 || longCount != 2 {
		t.Fatalf("expected staggered re-probe (short=%d want 3, long=%d want 2)", shortCount, longCount)
	}
}

type stubTransferNodeAPI struct {
	NodeAPI
	getCalls atomic.Int64
	offline  atomic.Bool
}

func (a *stubTransferNodeAPI) GetJob(ctx context.Context, id string) (Job, error) {
	a.getCalls.Add(1)
	if a.offline.Load() {
		return Job{}, statusErr(503, "offline")
	}
	return Job{ID: id, Mode: "push", Status: jobCompleted, BytesTotal: 10, BytesDone: 10}, nil
}

type stubTransferResolver struct {
	beta *stubTransferNodeAPI
}

func (r *stubTransferResolver) Nodes(context.Context) ([]NodeInfo, error) { return nil, nil }
func (r *stubTransferResolver) DialURL(string) (string, error)           { return "http://100.64.0.2:8644", nil }
func (r *stubTransferResolver) API(_ context.Context, id string) (NodeAPI, error) {
	if id == "beta" {
		if r.beta.offline.Load() {
			return nil, statusErr(503, "offline")
		}
		return r.beta, nil
	}
	return nil, statusErr(404, "not found")
}

func TestCompletedRemoteTransferIsCached(t *testing.T) {
	beta := &stubTransferNodeAPI{}
	s := newServer("alpha", netSystem, "ada@example.com", Roots{}, 1024)
	s.resolver = &stubTransferResolver{beta: beta}
	s.guiToken = "tok"
	s.tracks["t1"] = transferRec{
		Seq:      1,
		ID:       "t1",
		Req:      TransferRequest{Mode: "push", FromNode: "alpha", FromPath: "/a", ToNode: "beta", ToPath: "/b"},
		Runner:   "beta",
		RemoteID: "j1",
	}

	h := s.LocalHandler()
	newLocalReq := func(method, target string) *http.Request {
		req := httptest.NewRequest(method, "http://127.0.0.1"+target, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Authorization", "Bearer tok")
		return req
	}
	reqList := func() []Transfer {
		req := newLocalReq(http.MethodGet, "/v1/transfers")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != 200 {
			t.Fatalf("GET /v1/transfers -> %d %s", rr.Code, rr.Body.String())
		}
		var out struct {
			Transfers []Transfer `json:"transfers"`
		}
		if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Transfers
	}

	for i := 0; i < 3; i++ {
		trs := reqList()
		if len(trs) != 1 || trs[0].Job.Status != jobCompleted {
			t.Fatalf("iter %d got %+v", i, trs)
		}
	}
	if got := beta.getCalls.Load(); got != 1 {
		t.Fatalf("expected completed remote transfer to be queried once, got %d", got)
	}

	// Even if runner later goes offline, cached completed transfer still renders & clears cleanly.
	beta.offline.Store(true)
	if trs := reqList(); len(trs) != 1 || trs[0].Job.Status != jobCompleted {
		t.Fatalf("offline cached view got %+v", trs)
	}
	reqClear := newLocalReq(http.MethodPost, "/v1/transfers/clear")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, reqClear)
	if rr.Code != 200 {
		t.Fatalf("clear -> %d", rr.Code)
	}
	if trs := reqList(); len(trs) != 0 {
		t.Fatalf("expected cleared list, got %+v", trs)
	}
}
