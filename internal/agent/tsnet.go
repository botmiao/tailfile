package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
)

// ErrTsnetUnsupported is returned when --net tsnet is requested in a build
// compiled without the opt-in tsnet build tag.
var ErrTsnetUnsupported = errors.New("--net tsnet is experimental and not included in this build (rebuild with -tags tsnet)")

type tailnetRuntime struct {
	srv     *Server
	backend tailBackend
	token   string
	cancel  context.CancelFunc
	errCh   <-chan error
	done    <-chan struct{}
}

func runTailnet(ctx context.Context, cfg Config) error {
	localAddr := strings.TrimSpace(cfg.LocalAddr)
	var ln net.Listener
	if localAddr != "" {
		// Bind loopback listener FIRST and acquire state dir lock BEFORE touching
		// gui-token, jobs.json, or tsnet state so a second process cannot clobber
		// an already-running daemon's bearer token.
		var err error
		ln, err = listenLoopback(localAddr)
		if err != nil {
			return err
		}
	}
	lock, err := acquireStateLock(cfg.StateDir)
	if err != nil {
		if ln != nil {
			_ = ln.Close()
		}
		return err
	}
	defer lock.Close()

	rt, err := startTailnetRuntime(ctx, cfg, ln != nil)
	if err != nil {
		if ln != nil {
			_ = ln.Close()
		}
		return err
	}
	defer rt.Close()

	if ln != nil {
		log.Printf("tailfile %s GUI on http://%s (tailnet port %d, mode %s)", cfg.Hostname, ln.Addr().String(), cfg.Port, rt.backend.Mode())
	} else {
		log.Printf("tailfile %s listening on tailnet port %d (mode %s, loopback API disabled)", cfg.Hostname, cfg.Port, rt.backend.Mode())
	}
	log.Printf("state: %s", cfg.StateDir)
	log.Printf("drag-out cache: %s", rt.srv.currentCacheDir())
	if len(cfg.WriteRoots) == 0 {
		log.Printf("writes are disabled — pass --write to allow paste onto this node")
	}

	var localErr error
	if ln != nil {
		runCtx, cancelLocal := context.WithCancel(ctx)
		defer cancelLocal()
		go func() {
			<-rt.done
			cancelLocal()
		}()
		localErr = serveListener(runCtx, ln, rt.srv.LocalHandler())
	} else {
		select {
		case <-ctx.Done():
		case <-rt.done:
		}
	}
	rt.Close()
	select {
	case berr := <-rt.errCh:
		if berr != nil {
			return berr
		}
	default:
	}
	return localErr
}

func startTailnetRuntime(ctx context.Context, cfg Config, writeTokenFile bool) (*tailnetRuntime, error) {
	srv, token, err := prepareNode(cfg, writeTokenFile)
	if err != nil {
		return nil, err
	}
	choice, err := chooseNetMode(ctx, cfg.Net, probeSystemTailscaled)
	if err != nil {
		_ = srv.Close()
		return nil, err
	}
	log.Printf("tailfile: network mode %s (%s)", choice.Mode, choice.Why)
	srv.noteNet(cfg.Net, choice.Mode)

	var backend tailBackend
	switch choice.Mode {
	case netSystem:
		backend = &systemBackend{lc: choice.Client, port: cfg.Port}
		srv.mode = netSystem
	case netTsnet:
		b, err := startTsnet(cfg)
		if err != nil {
			_ = srv.Close()
			return nil, err
		}
		backend = b
		srv.mode = netTsnet
	default:
		_ = srv.Close()
		return nil, fmt.Errorf("unknown network mode %q", choice.Mode)
	}

	srv.whois = whoIsFunc(backend.Local())
	srv.outbound = backend.HTTP()
	srv.resolver = &tsResolver{lc: backend.Local(), srv: srv, port: cfg.Port, http: backend.HTTP()}

	runCtx, cancelRun := context.WithCancel(ctx)
	errCh := make(chan error, 2)
	done := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := watchOwner(runCtx, backend.Local(), srv, cfg.Owner); err != nil {
			log.Printf("tailfile: %v", err)
			errCh <- err
			cancelRun()
		}
	}()
	go func() {
		defer wg.Done()
		if err := backend.Serve(runCtx, srv.TailnetHandler()); err != nil && runCtx.Err() == nil {
			log.Printf("tailfile tailnet: %v", err)
			errCh <- err
			cancelRun()
		}
	}()
	go func() {
		wg.Wait()
		close(done)
	}()

	return &tailnetRuntime{
		srv:     srv,
		backend: backend,
		token:   token,
		cancel:  cancelRun,
		errCh:   errCh,
		done:    done,
	}, nil
}

func (r *tailnetRuntime) Close() {
	if r == nil {
		return
	}
	if r.cancel != nil {
		r.cancel()
	}
	if r.backend != nil {
		_ = r.backend.Close()
	}
	if r.done != nil {
		<-r.done
	}
	if r.srv != nil {
		_ = r.srv.Close()
	}
}

func randomHexToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

func prepareNode(cfg Config, writeTokenFile bool) (*Server, string, error) {
	roots := Roots{Read: cfg.ReadRoots, Write: cfg.WriteRoots}
	srv := newServer(cfg.Hostname, "", cfg.Owner, roots, cfg.ChunkSize)
	cacheDir, err := DefaultCacheDir()
	if err != nil {
		return nil, "", err
	}
	if err := srv.attachState(cfg.StateDir); err != nil {
		return nil, "", err
	}
	srv.initCacheDir(cacheDir)
	var token string
	if writeTokenFile {
		token, err = writeGUIToken(cfg.StateDir)
	} else {
		token, err = randomHexToken()
	}
	if err != nil {
		return nil, "", err
	}
	srv.guiToken = token
	return srv, token, nil
}

func whoIsFunc(lc *local.Client) func(*http.Request) (Identity, error) {
	return func(r *http.Request) (Identity, error) {
		if lc == nil {
			return Identity{}, statusErr(401, "not authenticated")
		}
		who, err := lc.WhoIs(r.Context(), r.RemoteAddr)
		if err != nil {
			return Identity{}, err
		}
		return identityFromWhoIs(who), nil
	}
}

func identityFromWhoIs(who *apitype.WhoIsResponse) Identity {
	id := Identity{}
	if who == nil {
		return id
	}
	if who.UserProfile != nil {
		id.Login = who.UserProfile.LoginName
		id.UserID = fmt.Sprint(who.UserProfile.ID)
	}
	if who.Node != nil {
		id.NodeName = who.Node.ComputedName
		id.NodeID = string(who.Node.StableID)
	}
	cap := tailcfg.PeerCapability(TailfileCap)
	if who.CapMap.HasCapability(cap) {
		id.GrantPresent = true
		for _, raw := range who.CapMap[cap] {
			id.GrantRaw = append(id.GrantRaw, append([]byte(nil), raw...))
		}
	}
	return id
}

var ownerRetrySteps = []time.Duration{
	3 * time.Second,
	7 * time.Second,
	13 * time.Second,
	23 * time.Second,
}

func watchOwner(ctx context.Context, lc *local.Client, srv *Server, configured string) error {
	if strings.TrimSpace(configured) != "" {
		srv.setOwner(configured)
		log.Printf("tailfile owner (configured): %s", configured)
		return nil
	}
	step := 0
	for {
		login, tagged, ok := selfIdentity(ctx, lc)
		if ok {
			owner, err := ResolveOwner(login, tagged, "")
			if err != nil {
				return err
			}
			srv.setOwner(owner)
			log.Printf("tailfile owner (this node's tailnet user): %s", owner)
			return nil
		}
		timer := time.NewTimer(ownerRetrySteps[step])
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if step+1 < len(ownerRetrySteps) {
			step++
		}
	}
}

func selfIdentity(ctx context.Context, lc *local.Client) (login string, tagged, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil || st == nil || st.Self == nil {
		return "", false, false
	}
	tagged = st.Self.IsTagged()
	if u, found := st.User[st.Self.UserID]; found {
		login = u.LoginName
	}
	if login == "" && !tagged {
		return "", false, false
	}
	return login, tagged, true
}

const defaultNodesCacheTTL = 17 * time.Second

var defaultPeerProbeTTLs = []time.Duration{
	19 * time.Second,
	23 * time.Second,
	29 * time.Second,
	31 * time.Second,
	37 * time.Second,
}

type cachedPeerProbe struct {
	at        time.Time
	agentURL  string
	agentOK   bool
	readOnly  bool
	readRoots []string
}

type nodesCall struct {
	done  chan struct{}
	nodes []NodeInfo
	err   error
}

type tsResolver struct {
	lc       *local.Client
	srv      *Server
	port     int
	http     *http.Client
	ttl      time.Duration
	peerTTLs []time.Duration

	mu        sync.Mutex
	cache     []NodeInfo
	at        time.Time
	peerCache map[string]cachedPeerProbe
	inflight  *nodesCall
}

func cloneNodeInfoSlice(src []NodeInfo) []NodeInfo {
	if len(src) == 0 {
		return nil
	}
	out := make([]NodeInfo, len(src))
	for i, n := range src {
		if len(n.ReadRoots) > 0 {
			n.ReadRoots = append([]string(nil), n.ReadRoots...)
		}
		if len(n.Addrs) > 0 {
			n.Addrs = append([]string(nil), n.Addrs...)
		}
		out[i] = n
	}
	return out
}

func (r *tsResolver) Nodes(ctx context.Context) ([]NodeInfo, error) {
	return r.nodes(ctx, false)
}

func (r *tsResolver) RefreshNodes(ctx context.Context) ([]NodeInfo, error) {
	return r.nodes(ctx, true)
}

func (r *tsResolver) peerProbeTTL(id string) time.Duration {
	if len(r.peerTTLs) > 0 {
		return r.peerTTLs[peerBucket(id, len(r.peerTTLs))]
	}
	if r.ttl > 0 {
		return r.ttl
	}
	return defaultPeerProbeTTLs[peerBucket(id, len(defaultPeerProbeTTLs))]
}

func peerBucket(id string, n int) int {
	if n <= 1 {
		return 0
	}
	var h uint32 = 2166136261
	for i := 0; i < len(id); i++ {
		h ^= uint32(id[i])
		h *= 16777619
	}
	return int(h % uint32(n))
}

func (r *tsResolver) nodes(ctx context.Context, force bool) ([]NodeInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ttl := r.ttl
	if ttl <= 0 {
		ttl = defaultNodesCacheTTL
	}
	for {
		r.mu.Lock()
		if !force && r.cache != nil && time.Since(r.at) < ttl {
			out := cloneNodeInfoSlice(r.cache)
			r.mu.Unlock()
			return out, nil
		}
		if r.inflight != nil {
			call := r.inflight
			r.mu.Unlock()
			select {
			case <-call.done:
				if force {
					continue
				}
				if call.err != nil {
					if (errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded)) && ctx.Err() == nil {
						continue
					}
					return nil, call.err
				}
				return cloneNodeInfoSlice(call.nodes), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		call := &nodesCall{done: make(chan struct{})}
		r.inflight = call
		r.mu.Unlock()

		nodes, err := r.probeNodes(ctx, force)

		r.mu.Lock()
		if err == nil {
			r.cache = cloneNodeInfoSlice(nodes)
			r.at = time.Now()
		}
		call.nodes = nodes
		call.err = err
		r.inflight = nil
		close(call.done)
		r.mu.Unlock()

		if err != nil {
			return nil, err
		}
		return cloneNodeInfoSlice(nodes), nil
	}
}

func (r *tsResolver) probeNodes(ctx context.Context, force bool) ([]NodeInfo, error) {
	st, err := r.lc.Status(ctx)
	if err != nil {
		return nil, err
	}
	nodes := make([]NodeInfo, 0, 1+len(st.Peer))
	if st.Self != nil {
		nodes = append(nodes, peerInfo(st, st.Self, true, r.port))
	}
	for _, p := range st.Peer {
		nodes = append(nodes, peerInfo(st, p, false, r.port))
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Self != nodes[j].Self {
			return nodes[i].Self
		}
		return nodes[i].Name < nodes[j].Name
	})

	now := time.Now()
	needProbe := make([]bool, len(nodes))

	r.mu.Lock()
	if r.peerCache == nil {
		r.peerCache = map[string]cachedPeerProbe{}
	}
	present := make(map[string]struct{}, len(nodes))
	for i := range nodes {
		if nodes[i].Self {
			info := r.srv.Info()
			nodes[i].AgentOK = true
			nodes[i].ReadOnly = info.ReadOnly
			nodes[i].ReadRoots = info.ReadRoots
			nodes[i].Online = true
			continue
		}
		id := nodes[i].ID
		present[id] = struct{}{}
		if !nodes[i].Online || nodes[i].AgentURL == "" {
			delete(r.peerCache, id)
			continue
		}
		if !force {
			if cached, ok := r.peerCache[id]; ok && cached.agentURL == nodes[i].AgentURL && now.Sub(cached.at) < r.peerProbeTTL(id) {
				nodes[i].AgentOK = cached.agentOK
				nodes[i].ReadOnly = cached.readOnly
				nodes[i].ReadRoots = append([]string(nil), cached.readRoots...)
				continue
			}
		}
		needProbe[i] = true
	}
	for id := range r.peerCache {
		if _, ok := present[id]; !ok {
			delete(r.peerCache, id)
		}
	}
	r.mu.Unlock()

	var wg sync.WaitGroup
	for i := range nodes {
		if !needProbe[i] {
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
			defer cancel()
			api := &httpAPI{base: nodes[i].AgentURL, http: r.http}
			if err := api.Health(pctx); err != nil {
				return
			}
			nodes[i].AgentOK = true
			if info, err := api.Info(pctx); err == nil {
				nodes[i].ReadOnly = info.ReadOnly
				nodes[i].ReadRoots = info.ReadRoots
			}
		}(i)
	}
	wg.Wait()

	if ctx.Err() == nil {
		doneAt := time.Now()
		r.mu.Lock()
		if r.peerCache == nil {
			r.peerCache = map[string]cachedPeerProbe{}
		}
		for i := range nodes {
			if !needProbe[i] {
				continue
			}
			r.peerCache[nodes[i].ID] = cachedPeerProbe{
				at:        doneAt,
				agentURL:  nodes[i].AgentURL,
				agentOK:   nodes[i].AgentOK,
				readOnly:  nodes[i].ReadOnly,
				readRoots: append([]string(nil), nodes[i].ReadRoots...),
			}
		}
		r.mu.Unlock()
	}
	return nodes, nil
}

func (r *tsResolver) API(ctx context.Context, id string) (NodeAPI, error) {
	nodes, err := r.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if n.ID == id || n.Name == id {
			if n.Self {
				return directAPI{s: r.srv}, nil
			}
			if n.AgentURL == "" {
				return nil, statusErr(404, "node %s has no tailscale address", id)
			}
			return &httpAPI{base: n.AgentURL, http: r.http}, nil
		}
	}
	return nil, statusErr(404, "unknown node %s", id)
}

func (r *tsResolver) DialURL(id string) (string, error) {
	nodes, err := r.Nodes(context.Background())
	if err != nil {
		return "", err
	}
	for _, n := range nodes {
		if n.ID == id || n.Name == id {
			if n.AgentURL == "" {
				return "", statusErr(404, "node %s has no tailscale address", id)
			}
			return n.AgentURL, nil
		}
	}
	return "", statusErr(404, "unknown node %s", id)
}

func peerInfo(st *ipnstate.Status, p *ipnstate.PeerStatus, self bool, port int) NodeInfo {
	id := strings.TrimSuffix(p.DNSName, ".")
	if id == "" {
		id = string(p.ID)
	}
	name := p.HostName
	if name == "" {
		name = id
	}
	var addrs []string
	var dial string
	for _, a := range p.TailscaleIPs {
		addrs = append(addrs, a.String())
		if dial == "" && a.Is4() {
			dial = fmt.Sprintf("http://%s:%d", a.String(), port)
		}
	}
	if dial == "" && len(p.TailscaleIPs) > 0 {
		dial = fmt.Sprintf("http://[%s]:%d", p.TailscaleIPs[0].String(), port)
	}
	login := ""
	if st != nil {
		if u, ok := st.User[p.UserID]; ok {
			login = u.LoginName
		}
	}
	return NodeInfo{
		ID: id, Name: name, OS: p.OS, Online: self || p.Online,
		AgentURL: dial, Login: login, Self: self, Addrs: addrs,
	}
}
