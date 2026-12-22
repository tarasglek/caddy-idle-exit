// Package idleexit makes Caddy exit once it has been idle for a timeout, for
// socket activation: systemd keeps the listening sockets and starts Caddy again
// on the next connection. Idle means no open TCP connection and no UDP packet
// read (QUIC has no connection objects at this layer) for the whole timeout.
package idleexit

import (
	"fmt"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/quic-go/quic-go"
	"go.uber.org/zap"
	"golang.org/x/net/ipv4"
)

// idle is process-wide because Caddy forces it: the TCP and UDP wrappers are
// separate modules, both rebuilt on every config reload, while Caddy keeps
// the pooled QUIC packet conn (and so its first wrapper) across reloads.
var idle = newTracker()

func init() {
	caddy.RegisterModule(IdleExit{})
	caddy.RegisterModule(IdleExitUDP{})
}

// drainMax bounds the wait for connections accepted just before shutdown.
const drainMax = 2 * time.Second

type tracker struct {
	exit      func()       // called once the process has been idle for timeout
	stopCaddy func() error // graceful caddy.Stop; replaced in tests

	mu       sync.Mutex
	timeout  time.Duration
	conns    int
	last     time.Time // latest activity: UDP read, last TCP close, (re)arm
	timer    *time.Timer
	lns      []net.Listener
	stopping bool          // shutdown began; the process is going away, never re-arm
	drained  chan struct{} // closed when the last counted conn closes during shutdown
}

func newTracker() *tracker {
	t := &tracker{stopCaddy: caddy.Stop}
	t.exit = func() {
		err := t.shutdown()
		log := caddy.Log()
		log.Info("idle exit", zap.Error(err))
		_ = log.Sync()
		if err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	return t
}

// arm (re)starts the idle countdown for a full timeout.
func (t *tracker) arm(timeout time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.timeout = timeout
	t.last = time.Now()
	t.armLocked(timeout)
}

func (t *tracker) armLocked(d time.Duration) {
	if t.stopping {
		return
	}
	if t.timer == nil {
		t.timer = time.AfterFunc(d, t.fire)
	} else {
		t.timer.Reset(d)
	}
}

// fire decides under the lock, from the activity state alone: a timer callback
// can be queued behind a close or a re-arm that already made it stale, so it
// never trusts having been scheduled. The decision and stopping are set in one
// critical section, so nothing can re-arm after it.
func (t *tracker) fire() {
	t.mu.Lock()
	if t.conns > 0 || t.stopping {
		t.mu.Unlock() // the last close re-arms
		return
	}
	if rem := t.timeout - time.Since(t.last); rem > 0 {
		t.armLocked(rem)
		t.mu.Unlock()
		return
	}
	t.stopping = true
	t.mu.Unlock()
	t.exit()
}

func (t *tracker) touchUDP() {
	t.mu.Lock()
	t.last = time.Now()
	t.mu.Unlock()
}

// track counts c as open until it is closed.
func (t *tracker) track(c net.Conn) net.Conn {
	t.mu.Lock()
	t.conns++
	t.mu.Unlock()
	return &conn{Conn: c, t: t}
}

type conn struct {
	net.Conn
	t    *tracker
	once sync.Once
}

func (c *conn) Close() error {
	c.once.Do(func() {
		c.t.mu.Lock()
		if c.t.conns--; c.t.conns == 0 {
			if c.t.drained != nil {
				close(c.t.drained)
				c.t.drained = nil
			}
			c.t.last = time.Now()
			c.t.armLocked(c.t.timeout)
		}
		c.t.mu.Unlock()
	})
	return c.Conn.Close()
}

// shutdown runs after fire has set stopping. It closes our listeners before
// caddy.Stop, so connections still queued stay in systemd's socket for the next
// start, then waits for those accepted between the idle decision and the close.
// Without it, requests aimed at that window failed (~4% of hits in a lab test).
// Known gap: Go's net/http drops an HTTP/1.1 request read after Shutdown began
// (server.go:2084).
func (t *tracker) shutdown() error {
	t.mu.Lock()
	lns := slices.Clone(t.lns) // each Close below makes Caddy close our wrapper, which edits t.lns
	t.mu.Unlock()
	for _, l := range lns {
		l.Close()
	}
	err := t.stopCaddy()
	t.mu.Lock()
	var done chan struct{}
	if t.conns > 0 {
		done = make(chan struct{})
		t.drained = done
	}
	t.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(drainMax):
			t.mu.Lock()
			n := t.conns
			t.mu.Unlock()
			caddy.Log().Warn("idle exit: connections still open after drain wait", zap.Int("conns", n), zap.Duration("waited", drainMax))
		}
	}
	return err
}

// IdleExit is the TCP listener wrapper: idle_exit <duration>.
type IdleExit struct {
	Timeout caddy.Duration `json:"timeout,omitempty"`
}

func (IdleExit) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "caddy.listeners.idle_exit", New: func() caddy.Module { return new(IdleExit) }}
}

func (ie *IdleExit) WrapListener(l net.Listener) net.Listener {
	idle.arm(time.Duration(ie.Timeout))
	idle.mu.Lock()
	idle.lns = append(idle.lns, l)
	idle.mu.Unlock()
	return &listener{Listener: l}
}

type listener struct{ net.Listener }

// Close drops l from the shutdown list: a reload closes the old listener.
func (l *listener) Close() error {
	idle.forget(l.Listener)
	return l.Listener.Close()
}

func (t *tracker) forget(l net.Listener) {
	t.mu.Lock()
	t.lns = slices.DeleteFunc(t.lns, func(x net.Listener) bool { return x == l })
	t.mu.Unlock()
}

func (l *listener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return idle.track(c), nil
}

func (ie *IdleExit) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next()
	if !d.NextArg() {
		return d.ArgErr()
	}
	t, err := caddy.ParseDuration(d.Val())
	if err != nil {
		return err
	}
	ie.Timeout = caddy.Duration(t)
	return nil
}

// IdleExitUDP is the packet conn wrapper (HTTP/3): every read batch counts as
// activity.
type IdleExitUDP struct{}

func (IdleExitUDP) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "caddy.packetconns.idle_exit", New: func() caddy.Module { return new(IdleExitUDP) }}
}

func (IdleExitUDP) WrapPacketConn(pc net.PacketConn) net.PacketConn { return wrapUDP(pc, idle) }

func (IdleExitUDP) UnmarshalCaddyfile(d *caddyfile.Dispenser) error { d.Next(); return nil }

// udpConn embeds *net.UDPConn so quic-go still sees every OOB method
// (SyscallConn, ReadMsgUDP, WriteMsgUDP, SetReadBuffer) and keeps ECN, GSO and
// buffer sizing. Only ReadBatch is added: quic-go prefers it over its own
// ipv4.NewPacketConn(conn) when present, so we can see each read.
type udpConn struct {
	*net.UDPConn
	batch *ipv4.PacketConn
	t     *tracker
}

func (c *udpConn) ReadBatch(ms []ipv4.Message, flags int) (int, error) {
	n, err := c.batch.ReadBatch(ms, flags)
	if n > 0 {
		c.t.touchUDP()
	}
	return n, err
}

var _ quic.OOBCapablePacketConn = (*udpConn)(nil)

// wrapUDP panics rather than fall back to an unwrapped conn: WrapPacketConn
// cannot return an error, and a silent fallback would let idle exit cut HTTP/3
// transfers.
func wrapUDP(pc net.PacketConn, t *tracker) *udpConn {
	// Caddy hands us its own wrapper (it closes the real conn itself); unwrap it.
	for {
		u, ok := pc.(interface{ Unwrap() net.PacketConn })
		if !ok {
			break
		}
		pc = u.Unwrap()
	}
	uc, ok := pc.(*net.UDPConn)
	if !ok {
		panic(fmt.Sprintf("idle_exit: packet conn is %T, not *net.UDPConn; cannot count UDP activity", pc))
	}
	return &udpConn{UDPConn: uc, batch: ipv4.NewPacketConn(uc), t: t}
}

var (
	_ caddy.ListenerWrapper   = (*IdleExit)(nil)
	_ caddyfile.Unmarshaler   = (*IdleExit)(nil)
	_ caddy.PacketConnWrapper = IdleExitUDP{}
	_ caddyfile.Unmarshaler   = IdleExitUDP{}
)
