package gui

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
)

func TestDesktopWindowHostLifecycleAndReclaim(t *testing.T) {
	nodes, wr, _ := fixtureNodes()
	sess := NewModelSession(nodes, wr)
	defer sess.Close()

	var reclaims, quits atomic.Int32
	host := newDesktopWindowHost(sess, true, false)
	host.trayActive = true
	host.reclaimDelay = 15 * time.Millisecond
	host.reclaimFn = func() { reclaims.Add(1) }
	host.quitFn = func() { quits.Add(1) }

	w1 := &mygo.Window{}
	host.win = w1

	// 1. CloseActionAsk prompts instead of closing.
	sess.CloseAction = CloseActionAsk
	prevented := false
	host.handleWindowClose(nil, func() { prevented = true })
	if !prevented || sess.Modal != ModalClosePrompt || host.wantQuitAfterClose {
		t.Fatalf("CloseActionAsk unexpected state: prevented=%v modal=%d wantQuit=%v", prevented, sess.Modal, host.wantQuitAfterClose)
	}
	sess.CancelClosePrompt()

	// 2. CloseActionTray allows window destruction without quitting and triggers delayed reclaim.
	sess.CloseAction = CloseActionTray
	prevented = false
	host.handleWindowClose(w1, func() { prevented = true })
	if prevented || host.wantQuitAfterClose {
		t.Fatalf("CloseActionTray unexpected state: prevented=%v wantQuit=%v", prevented, host.wantQuitAfterClose)
	}
	host.onWindowClosed(w1)
	host.onWindowAllClosed()
	if host.win != nil || quits.Load() != 0 {
		t.Fatalf("CloseActionTray cleared win=%v quits=%d", host.win, quits.Load())
	}

	deadline := time.Now().Add(time.Second)
	for reclaims.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if reclaims.Load() != 1 {
		t.Fatalf("expected 1 background reclaim after tray close, got %d", reclaims.Load())
	}

	// 3. Reopening before reclaimDelay cancels reclaim.
	w2 := &mygo.Window{}
	host.win = w2
	host.onWindowClosed(w2)
	w3 := &mygo.Window{}
	host.mu.Lock()
	host.cancelPendingReclaimLocked()
	host.win = w3
	host.mu.Unlock()
	time.Sleep(40 * time.Millisecond)
	if reclaims.Load() != 1 {
		t.Fatalf("reclaim ran despite window reopen: got %d, want 1", reclaims.Load())
	}

	// 4. CloseActionQuit sets wantQuitAfterClose, skips reclaim, and triggers quit on all-closed.
	sess.CloseAction = CloseActionQuit
	host.handleWindowClose(w3, func() { t.Fatal("CloseActionQuit must not prevent close") })
	if !host.wantQuitAfterClose {
		t.Fatal("CloseActionQuit did not set wantQuitAfterClose")
	}
	host.onWindowClosed(w3)
	host.onWindowAllClosed()
	time.Sleep(30 * time.Millisecond)
	if quits.Load() != 1 || reclaims.Load() != 1 {
		t.Fatalf("CloseActionQuit quits=%d reclaims=%d, want 1 and 1", quits.Load(), reclaims.Load())
	}

	// 5. OnBeforeQuit / OnQuitCanceled toggles quitting cleanly.
	host.setQuitting(true)
	if !host.isQuitting() {
		t.Fatal("setQuitting(true) did not set quitting")
	}
	host.setQuitting(false)
	if host.isQuitting() {
		t.Fatal("setQuitting(false) did not clear quitting")
	}

	// 6. Queued inbox closures while win == nil are tracked by HasPending and drained on reopen.
	ran := false
	sess.SetWake(host.wake)
	sess.enqueueUI(func() { ran = true })
	if !sess.HasPending() {
		t.Fatal("HasPending() = false after enqueueUI while win == nil, want true")
	}
	if n := sess.DrainPending(); n != 1 || !ran {
		t.Fatalf("DrainPending() = %d (ran=%v), want 1 (true)", n, ran)
	}
	if sess.HasPending() {
		t.Fatal("HasPending() = true after DrainPending(), want false")
	}
}
