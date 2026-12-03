package agent

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// Resolver finds other agents. The local orchestrator uses it to issue
// copy commands; it does not carry file bytes.
type Resolver interface {
	Nodes(ctx context.Context) ([]NodeInfo, error)
	API(ctx context.Context, id string) (NodeAPI, error)
	DialURL(id string) (string, error)
}

// RefreshableResolver optionally bypasses node-discovery caching when an explicit refresh is requested.
type RefreshableResolver interface {
	RefreshNodes(ctx context.Context) ([]NodeInfo, error)
}

// Server is one node agent plus, on the localhost listener, the orchestrator.
type Server struct {
	name    string
	mode    string
	osName  string
	roots   Roots
	uploads *Uploads
	jobs    *Jobs

	resolver       Resolver
	outbound       *http.Client
	remoteOverride func(baseURL string) (NodeAPI, error)

	trustLocal      bool
	whois           func(*http.Request) (Identity, error)
	allowPeerHeader bool
	peers           map[string]Identity

	mu           sync.Mutex
	owner        string
	netRequested string

	// guiToken is the per-start bearer for the localhost listener.
	// It is never logged. An empty token fails closed.
	guiToken string
	stateDir string

	// cacheDir is guarded by mu: the local GUI can change it at runtime.
	cacheDir     string
	cacheDefault string
	cacheCustom  bool
	selfID       string

	dropMu   sync.Mutex
	dropNode string
	dropDir  string

	trackMu            sync.Mutex
	tracks             map[string]transferRec
	completedTransfers map[string]Transfer
	nextTrackSeq       uint64
}

type transferRec struct {
	Seq      uint64 `json:"seq,omitempty"`
	ID       string
	Req      TransferRequest
	Runner   string
	RemoteID string
}

func newServer(name, mode, owner string, roots Roots, chunk int) *Server {
	s := &Server{
		name:               name,
		mode:               mode,
		osName:             runtime.GOOS,
		roots:              roots,
		uploads:            NewUploads(chunk),
		owner:              owner,
		tracks:             map[string]transferRec{},
		completedTransfers: map[string]Transfer{},
		cacheDir:           os.TempDir(),
	}
	s.jobs = newJobs(s)
	return s
}

func (s *Server) attachState(dir string) error {
	if dir == "" {
		return nil
	}
	s.stateDir = dir
	s.jobs.statePath = filepath.Join(dir, "jobs.json")
	if err := s.jobs.load(); err != nil {
		return err
	}
	return s.loadTracks()
}

func (s *Server) sortedTracks() []transferRec {
	s.trackMu.Lock()
	recs := make([]transferRec, 0, len(s.tracks))
	for _, rec := range s.tracks {
		recs = append(recs, rec)
	}
	s.trackMu.Unlock()
	sort.Slice(recs, func(i, j int) bool {
		if recs[i].Seq != recs[j].Seq {
			return recs[i].Seq < recs[j].Seq
		}
		return recs[i].ID < recs[j].ID
	})
	return recs
}

func isDemoFixtureNode(id string) bool {
	switch id {
	case "alpha", "beta", "gamma", "pixel", "phone":
		return true
	default:
		return false
	}
}

func isPollutedDemoTrack(rec transferRec) bool {
	if !isDemoFixtureNode(rec.Req.FromNode) || !isDemoFixtureNode(rec.Req.ToNode) {
		return false
	}
	return strings.Contains(rec.Req.FromPath, "tailfile-demo-") ||
		strings.Contains(rec.Req.ToPath, "tailfile-demo-")
}

func (s *Server) saveTracks() {
	if s.stateDir == "" {
		return
	}
	recs := s.sortedTracks()
	raw, err := json.MarshalIndent(struct {
		Transfers []transferRec `json:"transfers"`
	}{Transfers: recs}, "", "  ")
	if err != nil {
		log.Printf("tailfile: persist transfers: %v", err)
		return
	}
	if err := writeSecret(filepath.Join(s.stateDir, "transfers.json"), raw); err != nil {
		log.Printf("tailfile: persist transfers: %v", err)
	}
}

func (s *Server) loadTracks() error {
	if s.stateDir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(s.stateDir, "transfers.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var disk struct {
		Transfers []transferRec `json:"transfers"`
	}
	if err := json.Unmarshal(raw, &disk); err != nil {
		return err
	}
	pruned := false
	migrated := false
	s.trackMu.Lock()
	var maxSeq uint64
	for _, rec := range disk.Transfers {
		if rec.ID == "" {
			continue
		}
		if s.mode != "demo" && isPollutedDemoTrack(rec) {
			pruned = true
			continue
		}
		if rec.Seq > maxSeq {
			maxSeq = rec.Seq
		}
		s.tracks[rec.ID] = rec
	}
	for id, rec := range s.tracks {
		if rec.Seq == 0 {
			maxSeq++
			rec.Seq = maxSeq
			s.tracks[id] = rec
			migrated = true
		}
	}
	s.nextTrackSeq = maxSeq
	s.trackMu.Unlock()
	if pruned {
		log.Printf("tailfile: pruned stale demo transfer history from %s", filepath.Join(s.stateDir, "transfers.json"))
	}
	if pruned || migrated {
		s.saveTracks()
	}
	return nil
}

func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	if s.jobs != nil {
		s.jobs.mu.Lock()
		runs := make([]*runningJob, 0, len(s.jobs.all))
		for _, r := range s.jobs.all {
			runs = append(runs, r)
		}
		s.jobs.mu.Unlock()
		for _, r := range runs {
			r.mu.Lock()
			cancel := r.cancel
			wake := r.wake
			r.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			if wake != nil {
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		}
	}
	if s.uploads != nil {
		return s.uploads.Close()
	}
	return nil
}

func (s *Server) openRemote(base string) (NodeAPI, error) {
	base = strings.TrimRight(base, "/")
	if s.remoteOverride != nil {
		return s.remoteOverride(base)
	}
	if base == "" {
		return nil, statusErr(400, "missing peer url")
	}
	return &httpAPI{base: base, http: s.outbound}, nil
}

func (s *Server) TailnetHandler() http.Handler {
	mux := http.NewServeMux()
	s.fileRoutes(mux)
	return s.withAuth(false, mux)
}

func (s *Server) LocalHandler() http.Handler {
	mux := http.NewServeMux()
	s.fileRoutes(mux)
	s.localRoutes(mux)
	return s.withAuth(true, mux)
}

func (s *Server) withAuth(local bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if local {
			setLocalCORS(w, r)
			if err := s.allowLocal(r); err != nil {
				writeErr(w, err)
				return
			}
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		} else {
			if err := s.allowTailnet(r); err != nil {
				writeErr(w, err)
				return
			}
			if _, err := s.authenticateTailnet(r); err != nil {
				writeErr(w, err)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

type rootCtxKey struct{}

func withRoots(ctx context.Context, roots Roots) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, rootCtxKey{}, roots)
}

func (s *Server) rootsFor(ctx context.Context) Roots {
	if ctx != nil {
		if roots, ok := ctx.Value(rootCtxKey{}).(Roots); ok {
			return roots
		}
	}
	return s.roots
}

func (s *Server) authenticateTailnet(r *http.Request) (Identity, error) {
	if s.whois == nil {
		return Identity{}, statusErr(401, "not authenticated")
	}
	id, err := s.whois(r)
	if err != nil {
		return Identity{}, statusErr(401, "not authenticated: %v", err)
	}
	if id.GrantPresent {
		grants, err := parseGrants(id.GrantRaw)
		if err != nil {
			return Identity{}, err
		}
		narrowed := narrowToGrant(s.roots, grants)
		*r = *r.WithContext(withRoots(r.Context(), narrowed))
		return id, nil
	}
	owner := s.ownerLogin()
	if owner == "" {
		return Identity{}, statusErr(503, "tailnet owner is not known yet")
	}
	if !strings.EqualFold(id.Login, owner) {
		log.Printf("tailfile: denied %s (%s) — owner is %s", id.Login, id.NodeName, owner)
		return Identity{}, statusErr(403, "caller %s is not the node owner", id.Login)
	}
	return id, nil
}

// loopbackWhoIs is installed only in demo mode and tests.
// Production tailnet handlers never honor X-Tailfile-Loopback-Peer.
func (s *Server) loopbackWhoIs(r *http.Request) (Identity, error) {
	if !s.allowPeerHeader {
		return Identity{}, statusErr(401, "loopback identity is disabled")
	}
	name := r.Header.Get("X-Tailfile-Loopback-Peer")
	id, ok := s.peers[name]
	if !ok || name == "" {
		return Identity{}, statusErr(401, "unknown loopback peer")
	}
	return id, nil
}
