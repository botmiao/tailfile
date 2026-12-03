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

	// 1b. CloseActionMinimize prevents close without quitting or triggering reclaim.
	sess.CloseAction = CloseActionMinimize
	prevented = false
	host.handleWindowClose(nil, func() { prevented = true })
	if !prevented || host.wantQuitAfterClose || reclaims.Load() != 0 {
		t.Fatalf("CloseActionMinimize unexpected state: prevented=%v wantQuit=%v reclaims=%d", prevented, host.wantQuitAfterClose, reclaims.Load())
	}

	// 2. CloseActionTray allows window destruction without quitting and triggers delayed reclaim.
	sess.CloseAction = CloseActionTray
	prevented = false
	host.handleWindowClose(w1, func() { prevented = true })
	if prevented || host.wantQuitAfterClose {
		t.Fatalf("CloseActionTray unexpected state: prevented=%v wantQuit=%v", prevented, host.wantQuitAfterClose)
	}
	host.onWindowClosed(w1)
	host.onWindowAllClosed()
	host.mu.Lock()
	winAfterClose := host.win
	host.mu.Unlock()
	if winAfterClose != nil || quits.Load() != 0 {
		t.Fatalf("CloseActionTray cleared win=%v quits=%d", winAfterClose, quits.Load())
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
	host.mu.Lock()
	host.win = w2
	host.mu.Unlock()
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
	host.mu.Lock()
	wantQuit := host.wantQuitAfterClose
	host.mu.Unlock()
	if !wantQuit {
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

func TestDesktopWindowHostReclaimGenerationAndConcurrency(t *testing.T) {
	nodes, wr, _ := fixtureNodes()
	sess := NewModelSession(nodes, wr)
	defer sess.Close()

	var reclaims atomic.Int32
	host := newDesktopWindowHost(sess, true, false)
	host.trayActive = true
	host.reclaimDelay = time.Hour
	host.reclaimFn = func() { reclaims.Add(1) }

	// 1. Stale generation callback must not trigger reclaim or clear a newer timer.
	w1 := &mygo.Window{}
	host.mu.Lock()
	host.win = w1
	host.mu.Unlock()
	host.onWindowClosed(w1)

	host.mu.Lock()
	gen1 := host.reclaimGen
	host.mu.Unlock()

	w2 := &mygo.Window{}
	host.mu.Lock()
	host.cancelPendingReclaimLocked()
	host.win = w2
	host.mu.Unlock()
	host.onWindowClosed(w2)

	host.mu.Lock()
	gen2 := host.reclaimGen
	timer2 := host.reclaimTimer
	host.mu.Unlock()
	if gen2 <= gen1 || timer2 == nil {
		t.Fatalf("expected gen2 > gen1 (%d > %d) and non-nil timer2", gen2, gen1)
	}

	host.runReclaimIfHidden(gen1)

	host.mu.Lock()
	gotTimer := host.reclaimTimer
	host.cancelPendingReclaimLocked()
	host.mu.Unlock()
	if reclaims.Load() != 0 {
		t.Fatalf("stale generation %d triggered reclaim: got %d, want 0", gen1, reclaims.Load())
	}
	if gotTimer != timer2 {
		t.Fatalf("stale generation %d cleared newer reclaimTimer", gen1)
	}

	// 2. Tight-delay concurrency stress across rapid close/reopen iterations.
	reclaims.Store(0)
	host.reclaimDelay = time.Nanosecond
	for i := 0; i < 50; i++ {
		w := &mygo.Window{}
		host.mu.Lock()
		host.win = w
		host.mu.Unlock()
		host.onWindowClosed(w)

		host.mu.Lock()
		host.cancelPendingReclaimLocked()
		host.win = &mygo.Window{}
		host.mu.Unlock()
	}

	finalWin := &mygo.Window{}
	host.mu.Lock()
	host.win = finalWin
	host.mu.Unlock()
	host.onWindowClosed(finalWin)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		host.mu.Lock()
		timerNil := host.reclaimTimer == nil
		host.mu.Unlock()
		if timerNil && reclaims.Load() >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	host.mu.Lock()
	timerNil := host.reclaimTimer == nil
	host.cancelPendingReclaimLocked()
	host.mu.Unlock()
	if !timerNil || reclaims.Load() < 1 {
		t.Fatalf("expected final reclaim to complete: timerNil=%v reclaims=%d", timerNil, reclaims.Load())
	}
}
