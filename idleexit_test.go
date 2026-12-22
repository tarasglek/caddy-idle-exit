package idleexit

import (
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/caddyserver/caddy/v2"
	"golang.org/x/net/ipv4"
)

const timeout = 2 * time.Second

// fakeTracker returns a tracker whose exit only sets a flag. Inside a synctest
// bubble time.Sleep advances a fake clock, so nothing here waits in real time.
func fakeTracker() (*tracker, *atomic.Bool) {
	var exited atomic.Bool
	return &tracker{exit: func() { exited.Store(true) }}, &exited
}

func pipe(t *testing.T) net.Conn {
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	return a
}

// sleep advances the fake clock by d and lets every timer due by then run.
func sleep(d time.Duration) { time.Sleep(d); synctest.Wait() }

func TestNoExitWhileTCPConnOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, exited := fakeTracker()
		tr.arm(timeout)
		c := tr.track(pipe(t))
		sleep(time.Hour)
		if exited.Load() {
			t.Fatal("exited with an open connection")
		}
		c.Close()
		sleep(timeout - 1)
		if exited.Load() {
			t.Fatal("exited before a full timeout after the last close")
		}
		sleep(1)
		if !exited.Load() {
			t.Fatal("no exit one timeout after the last close")
		}
	})
}

func TestExitAfterIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, exited := fakeTracker()
		tr.arm(timeout)
		sleep(timeout - 1)
		if exited.Load() {
			t.Fatal("exited early")
		}
		sleep(1)
		if !exited.Load() {
			t.Fatal("did not exit when idle")
		}
	})
}

func TestUDPActivityDefersExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, exited := fakeTracker()
		tr.arm(timeout)
		// A long UDP transfer: packets keep arriving well past the first deadline.
		for range 10 {
			sleep(timeout / 2)
			tr.touchUDP()
		}
		if exited.Load() {
			t.Fatal("exited during UDP traffic")
		}
		sleep(timeout)
		if !exited.Load() {
			t.Fatal("no exit one timeout after the last datagram")
		}
	})
}

func TestExitRechecksUDP(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, exited := fakeTracker()
		tr.arm(timeout)
		sleep(timeout - time.Second)
		tr.touchUDP() // lands after the countdown started, before it fires
		sleep(time.Second)
		if exited.Load() {
			t.Fatal("timer fired without re-checking UDP")
		}
		sleep(timeout - time.Second - 1) // rearmed for the remainder, not a full timeout
		if exited.Load() {
			t.Fatal("exited early")
		}
		sleep(1)
		if !exited.Load() {
			t.Fatal("did not exit one timeout after the datagram")
		}
	})
}

func TestExitRechecksTCP(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, exited := fakeTracker()
		tr.arm(timeout)
		sleep(timeout - 1)
		c := tr.track(pipe(t)) // opens just before the countdown fires
		sleep(1)
		if exited.Load() {
			t.Fatal("timer fired with an open connection")
		}
		sleep(time.Minute)
		c.Close()
		c.Close() // a second Close must not underflow the count
		sleep(timeout)
		if !exited.Load() {
			t.Fatal("no exit after the connection closed")
		}
	})
}

// ReadBatch must still deliver the datagrams and record the activity.
func TestReadBatchRecordsActivity(t *testing.T) {
	tr, _ := fakeTracker()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	w := wrapUDP(pc, tr)
	cl, err := net.Dial("udp", pc.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	if _, err := cl.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	ms := []ipv4.Message{{Buffers: [][]byte{make([]byte, 64)}}}
	n, err := w.ReadBatch(ms, 0) // blocks until the datagram is queued
	if err != nil || n != 1 || string(ms[0].Buffers[0][:ms[0].N]) != "ping" {
		t.Fatalf("ReadBatch = %d, %v, %q", n, err, ms[0].Buffers[0][:ms[0].N])
	}
	if tr.last.IsZero() {
		t.Fatal("ReadBatch did not record activity")
	}
}

// A conn we cannot see through must fail loudly, not silently lose UDP counting.
func TestWrapUDPRejectsOtherConns(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic for a non-UDPConn packet conn")
		}
	}()
	wrapUDP(struct{ net.PacketConn }{}, idle)
}

type fakeListener struct {
	net.Listener
	closed atomic.Bool
}

func (l *fakeListener) Close() error { l.closed.Store(true); return nil }

// Listeners must be closed before caddy.Stop, so nothing new is accepted while stopping.
func TestShutdownClosesListenersFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, _ := fakeTracker()
		markStopping(tr)
		l := &fakeListener{}
		tr.lns = append(tr.lns, l)
		var closedAtStop bool
		tr.stopCaddy = func() error { closedAtStop = l.closed.Load(); return nil }
		if err := tr.shutdown(); err != nil || !closedAtStop {
			t.Fatalf("err=%v listener closed at Stop=%v", err, closedAtStop)
		}
	})
}

// A conn accepted just before shutdown is waited for, and its close must not re-arm an exit.
func TestShutdownWaitsForCountedConn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, exited := fakeTracker()
		tr.arm(timeout)
		markStopping(tr)
		tr.stopCaddy = func() error { return nil }
		c := tr.track(pipe(t))
		var done atomic.Bool
		go func() { tr.shutdown(); done.Store(true) }()
		sleep(drainMax - 1)
		if done.Load() {
			t.Fatal("shutdown returned with a counted conn open")
		}
		c.Close()
		synctest.Wait()
		if !done.Load() {
			t.Fatal("shutdown did not return after the last conn closed")
		}
		sleep(time.Hour)
		if exited.Load() {
			t.Fatal("a close during shutdown re-armed the exit")
		}
	})
}

// A client that never closes must not hold the exit up forever.
func TestShutdownDrainIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, _ := fakeTracker()
		markStopping(tr)
		tr.stopCaddy = func() error { return nil }
		tr.track(pipe(t))
		var done atomic.Bool
		go func() { tr.shutdown(); done.Store(true) }()
		sleep(drainMax - 1)
		if done.Load() {
			t.Fatal("returned early")
		}
		sleep(1)
		if !done.Load() {
			t.Fatal("drain wait not bounded by drainMax")
		}
	})
}

// A timer callback queued behind a close must see the fresh activity and not exit.
func TestFireRightAfterCloseDoesNotExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, exited := fakeTracker()
		tr.arm(timeout)
		c := tr.track(pipe(t))
		sleep(time.Hour)
		c.Close()
		tr.fire() // what a stale, already-queued timer callback does
		if exited.Load() {
			t.Fatal("exited immediately after a close")
		}
		sleep(timeout)
		if !exited.Load() {
			t.Fatal("no exit one timeout after the close")
		}
	})
}

// Once the exit is decided nothing may start a second one.
func TestNothingRearmsAfterDecision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, _ := fakeTracker()
		var exits atomic.Int32
		tr.exit = func() { exits.Add(1) }
		tr.arm(timeout)
		sleep(timeout)
		tr.arm(timeout) // e.g. a config reload racing the exit
		c := tr.track(pipe(t))
		c.Close()
		sleep(time.Hour)
		if exits.Load() != 1 {
			t.Fatalf("exit called %d times", exits.Load())
		}
	})
}

// A countdown still pending when the exit was decided (e.g. re-armed by a reload) must not start a second exit.
func TestStoppingSuppressesPendingTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, exited := fakeTracker()
		tr.arm(timeout)
		markStopping(tr)
		sleep(time.Hour)
		if exited.Load() {
			t.Fatal("timer fired an exit while stopping")
		}
	})
}

// markStopping is what fire does when it decides to exit, without calling exit.
func markStopping(t *tracker) { t.mu.Lock(); t.stopping = true; t.mu.Unlock() }

// A config reload closes the old listener; it must leave the list, or the list grows by one per reload.
func TestClosedListenerLeavesList(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	before := len(idle.lns)
	l := (&IdleExit{Timeout: caddy.Duration(time.Hour)}).WrapListener(ln)
	if got := len(idle.lns); got != before+1 {
		t.Fatalf("after wrap: %d listeners, want %d", got, before+1)
	}
	l.Close()
	if got := len(idle.lns); got != before {
		t.Fatalf("after close: %d listeners, want %d", got, before)
	}
}

// closeHook is an inner listener whose Close runs a hook, like Caddy closing our wrapper when its accept loop ends.
type closeHook struct {
	net.Listener
	hook func()
}

func (c *closeHook) Close() error { c.hook(); return nil }

// Shutdown closes listeners while Caddy closes the wrappers (which edit the list): no listener may be skipped or nil.
func TestShutdownSurvivesWrapperCloses(t *testing.T) {
	saved := idle
	defer func() { idle = saved }()
	idle = &tracker{stopCaddy: func() error { return nil }}
	closed := 0
	for range 3 {
		in := &closeHook{}
		in.hook = func() { closed++; idle.forget(in) }
		idle.lns = append(idle.lns, in)
	}
	if err := idle.shutdown(); err != nil {
		t.Fatal(err)
	}
	if closed != 3 || len(idle.lns) != 0 {
		t.Fatalf("closed %d of 3, %d left in list", closed, len(idle.lns))
	}
}
