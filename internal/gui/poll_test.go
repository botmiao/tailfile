package gui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailfile.local/internal/agent"
)

func TestPollIntervalActiveVsIdle(t *testing.T) {
	nodes, wr, _ := fixtureNodes()
	s := NewModelSession(nodes, wr)
	defer s.Close()

	if got := s.PollInterval(); got != PollIntervalIdle {
		t.Fatalf("idle PollInterval = %v, want %v", got, PollIntervalIdle)
	}

	s.Offline = true
	if got := s.PollInterval(); got != PollIntervalActive {
		t.Fatalf("offline PollInterval = %v, want %v", got, PollIntervalActive)
	}
	s.Offline = false

	for _, status := range []string{"queued", "running", "conflict"} {
		s.Transfers = []agent.Transfer{{ID: "t1", Job: agent.Job{ID: "j1", Status: status}}}
		if got := s.PollInterval(); got != PollIntervalActive {
			t.Fatalf("transfer status %q PollInterval = %v, want %v", status, got, PollIntervalActive)
		}
	}

	s.Transfers = []agent.Transfer{{ID: "t1", Job: agent.Job{ID: "j1", Status: "completed"}}}
	if got := s.PollInterval(); got != PollIntervalIdle {
		t.Fatalf("completed transfer PollInterval = %v, want %v", got, PollIntervalIdle)
	}

	s.Jobs = []agent.Job{{ID: "j2", Status: "running"}}
	if got := s.PollInterval(); got != PollIntervalActive {
		t.Fatalf("running job PollInterval = %v, want %v", got, PollIntervalActive)
	}

	s.Jobs = []agent.Job{{ID: "j2", Status: "canceled"}}
	if got := s.PollInterval(); got != PollIntervalIdle {
		t.Fatalf("canceled job PollInterval = %v, want %v", got, PollIntervalIdle)
	}
}

func TestPollTickSkipsWakeWhenUnchanged(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	state := t.TempDir()
	conn, err := agent.StartEmbedded(ctx, agent.Config{Demo: true, StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	sess := NewSession(conn, GUIOptions{})
	defer sess.Close()

	var wakes atomic.Int64
	sess.SetWake(func() {
		wakes.Add(1)
	})

	if err := sess.WaitIdle(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	wakesAfterInit := wakes.Load()

	// Unchanged polls must not wake the UI thread or enqueue redraw callbacks.
	for i := 0; i < 3; i++ {
		sess.PollTick(false)
		if err := sess.WaitIdle(5 * time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if got := wakes.Load(); got != wakesAfterInit {
		t.Fatalf("unchanged PollTick woke UI thread: before=%d after=%d", wakesAfterInit, got)
	}

	// Trigger a real backend transfer so Jobs/Transfers change and verify PollTick wakes UI.
	var betaRoot string
	for _, n := range sess.Nodes {
		if n.ID == "beta" {
			betaRoot = n.ReadRoots[0]
		}
	}
	if err := os.WriteFile(filepath.Join(betaRoot, "hello.txt"), []byte("conflict target"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Client.StartTransfer(ctx, agent.TransferRequest{
		Mode:     "push",
		FromNode: "alpha",
		FromPath: filepath.Join(sess.Nodes[0].ReadRoots[0], "hello.txt"),
		ToNode:   "beta",
		ToPath:   filepath.Join(betaRoot, "hello.txt"),
	}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for wakes.Load() == wakesAfterInit && time.Now().Before(deadline) {
		sess.PollTick(false)
		if err := sess.WaitIdle(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if wakes.Load() <= wakesAfterInit {
		t.Fatalf("changed backend state did not wake UI thread: before=%d after=%d", wakesAfterInit, wakes.Load())
	}
}

func TestBackgroundPollerPausesWhenHiddenAndExitsOnClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	state := t.TempDir()
	conn, err := agent.StartEmbedded(ctx, agent.Config{Demo: true, StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	sess := NewSession(conn, GUIOptions{})
	sess.idlePollInterval = 20 * time.Millisecond
	sess.activePollInterval = 10 * time.Millisecond
	defer sess.Close()

	if err := sess.WaitIdle(5 * time.Second); err != nil {
		t.Fatal(err)
	}

	sess.StartBackgroundPoller(false)
	time.Sleep(80 * time.Millisecond)
	hiddenCount := sess.PollCount()
	time.Sleep(80 * time.Millisecond)
	if got := sess.PollCount(); got != hiddenCount {
		t.Fatalf("background poller fired while hidden: before=%d after=%d", hiddenCount, got)
	}

	sess.SetWindowVisible(true)
	deadline := time.Now().Add(2 * time.Second)
	for sess.PollCount() == hiddenCount && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if sess.PollCount() <= hiddenCount {
		t.Fatalf("background poller did not resume on SetWindowVisible(true): before=%d after=%d", hiddenCount, sess.PollCount())
	}

	sess.SetWindowVisible(false)
	time.Sleep(40 * time.Millisecond)
	pausedAt := sess.PollCount()
	time.Sleep(80 * time.Millisecond)
	if got := sess.PollCount(); got != pausedAt {
		t.Fatalf("background poller did not pause on SetWindowVisible(false): before=%d after=%d", pausedAt, got)
	}

	sess.Close()
}

func TestNewSessionOfflineStartsWithActivePollInterval(t *testing.T) {
	sess := NewSession(&agent.Conn{
		Mode:     agent.ConnOffline,
		StateDir: t.TempDir(),
	}, GUIOptions{})
	defer sess.Close()

	sess.pollMu.Lock()
	active := sess.pollActiveWork
	sess.pollMu.Unlock()
	if !active {
		t.Fatal("ConnOffline session pollActiveWork = false, want true")
	}
	if got := sess.PollInterval(); got != PollIntervalActive {
		t.Fatalf("ConnOffline PollInterval = %v, want %v", got, PollIntervalActive)
	}
}

func TestPollTickStaggersNodesAndSkipsUnnecessaryHealth(t *testing.T) {
	var mu sync.Mutex
	counts := map[string]int{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.URL.RequestURI()]++
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/v1/nodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"nodes": []agent.NodeInfo{{ID: "alpha", Name: "alpha", Online: true, AgentOK: true, Self: true}},
			})
		case "/v1/local/settings":
			_ = json.NewEncoder(w).Encode(agent.Settings{})
		case "/v1/transfers":
			_ = json.NewEncoder(w).Encode(map[string]any{"transfers": []agent.Transfer{}})
		case "/v1/jobs":
			_ = json.NewEncoder(w).Encode(map[string]any{"jobs": []agent.Job{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	now := time.Unix(1_700_000_000, 0)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	client := agent.NewClient(ts.URL)
	sess := NewSession(&agent.Conn{
		Mode:     agent.ConnAttached,
		Client:   client,
		LocalURL: ts.URL,
		StateDir: t.TempDir(),
	}, GUIOptions{})
	sess.nowFn = nowFn
	defer sess.Close()

	if err := sess.WaitIdle(5 * time.Second); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	refreshCalls := counts["/v1/nodes?refresh=1"]
	mu.Unlock()
	if refreshCalls != 1 {
		t.Fatalf("expected RefreshAll to call /v1/nodes?refresh=1 once, got %d", refreshCalls)
	}

	// At +5s and +10s (< PollNodesIdle=13s), PollTick must NOT hit /v1/health or /v1/nodes.
	advance(PollIntervalIdle)
	sess.PollTick(false)
	if err := sess.WaitIdle(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	advance(PollIntervalIdle)
	sess.PollTick(false)
	if err := sess.WaitIdle(5 * time.Second); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	healthCalls := counts["/v1/health"]
	nodePollCalls := counts["/v1/nodes"]
	transferCalls := counts["/v1/transfers"]
	jobCalls := counts["/v1/jobs"]
	mu.Unlock()
	if healthCalls != 0 {
		t.Fatalf("expected 0 /v1/health calls while attached & healthy, got %d", healthCalls)
	}
	if nodePollCalls != 0 {
		t.Fatalf("expected 0 /v1/nodes calls before PollNodesIdle (%v), got %d", PollNodesIdle, nodePollCalls)
	}
	if transferCalls < 3 || jobCalls < 3 {
		t.Fatalf("expected Transfers/Jobs calls on RefreshAll + 2 ticks, got transfers=%d jobs=%d", transferCalls, jobCalls)
	}

	// Crossing PollNodesIdle (13s) triggers one cached /v1/nodes poll.
	advance(PollIntervalIdle)
	sess.PollTick(false)
	if err := sess.WaitIdle(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	nodePollCalls = counts["/v1/nodes"]
	healthCalls = counts["/v1/health"]
	mu.Unlock()
	if nodePollCalls != 1 || healthCalls != 0 {
		t.Fatalf("expected 1 /v1/nodes call and 0 /v1/health after 15s, got nodes=%d health=%d", nodePollCalls, healthCalls)
	}
}
