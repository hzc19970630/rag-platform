// Package pubsubtest provides a lightweight, in-process RESP2 Pub/Sub broker
// for unit tests with deterministic subscriber-drop and full-outage controls.
package pubsubtest

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type subscriberConn struct {
	mu   sync.Mutex
	conn net.Conn
}

func (s *subscriberConn) write(payload string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.conn.Write([]byte(payload))
}

// Broker is a gated in-process RESP2 Pub/Sub server supporting PING, HELLO,
// SUBSCRIBE, UNSUBSCRIBE, PUBLISH, and QUIT.
type Broker struct {
	ln       net.Listener
	mu       sync.Mutex
	outage   bool
	stopped  bool
	subs     map[string]map[*subscriberConn]struct{}
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
	stopOnce sync.Once
}

// Start launches a local TCP RESP2 Pub/Sub broker and registers Stop with
// t.Cleanup so tests never leak listeners or goroutines.
func Start(t testing.TB) *Broker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis pubsub: %v", err)
	}
	b := &Broker{
		ln:    ln,
		subs:  make(map[string]map[*subscriberConn]struct{}),
		conns: make(map[net.Conn]struct{}),
	}
	t.Cleanup(b.Stop)
	b.wg.Add(1)
	go b.acceptLoop()
	return b
}

// Addr returns the host:port address the broker is listening on.
func (b *Broker) Addr() string {
	return b.ln.Addr().String()
}

// DropSubscribers forcibly closes every TCP connection that currently holds a
// Pub/Sub subscription while keeping the listener open for immediate reconnect.
func (b *Broker) DropSubscribers() {
	b.mu.Lock()
	seen := make(map[net.Conn]struct{})
	var toClose []net.Conn
	for _, set := range b.subs {
		for s := range set {
			if _, dup := seen[s.conn]; !dup {
				seen[s.conn] = struct{}{}
				toClose = append(toClose, s.conn)
			}
		}
	}
	b.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

// SetOutage toggles a full broker outage without releasing the bound port.
// When down is true, all active connections are closed and new connections are
// rejected immediately until SetOutage(false) is called.
func (b *Broker) SetOutage(down bool) {
	b.mu.Lock()
	b.outage = down
	var toClose []net.Conn
	if down {
		toClose = make([]net.Conn, 0, len(b.conns))
		for c := range b.conns {
			toClose = append(toClose, c)
		}
		clear(b.conns)
		clear(b.subs)
	}
	b.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

// Stop closes the listener and all active connections and waits for all broker
// goroutines to exit. Safe to call multiple times.
func (b *Broker) Stop() {
	b.stopOnce.Do(func() {
		b.mu.Lock()
		b.stopped = true
		toClose := make([]net.Conn, 0, len(b.conns))
		for c := range b.conns {
			toClose = append(toClose, c)
		}
		clear(b.conns)
		clear(b.subs)
		b.mu.Unlock()
		_ = b.ln.Close()
		for _, c := range toClose {
			_ = c.Close()
		}
		b.wg.Wait()
	})
}

func (b *Broker) acceptLoop() {
	defer b.wg.Done()
	for {
		conn, err := b.ln.Accept()
		if err != nil {
			return
		}
		b.mu.Lock()
		if b.stopped {
			b.mu.Unlock()
			_ = conn.Close()
			return
		}
		if b.outage {
			b.mu.Unlock()
			_ = conn.Close()
			continue
		}
		b.conns[conn] = struct{}{}
		b.mu.Unlock()

		sub := &subscriberConn{conn: conn}
		b.wg.Add(1)
		go b.handleConn(sub)
	}
}

func (b *Broker) handleConn(sub *subscriberConn) {
	defer b.wg.Done()
	defer func() {
		b.mu.Lock()
		delete(b.conns, sub.conn)
		for _, set := range b.subs {
			delete(set, sub)
		}
		b.mu.Unlock()
		_ = sub.conn.Close()
	}()

	r := bufio.NewReader(sub.conn)
	for {
		args, err := readRESPArray(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		if !b.handleCommand(sub, args) {
			return
		}
	}
}

func (b *Broker) handleCommand(sub *subscriberConn, args []string) bool {
	switch strings.ToUpper(args[0]) {
	case "HELLO":
		sub.write("-ERR unknown command 'HELLO'\r\n")
	case "PING":
		sub.write("+PONG\r\n")
	case "SUBSCRIBE":
		for idx, ch := range args[1:] {
			b.mu.Lock()
			if b.subs[ch] == nil {
				b.subs[ch] = make(map[*subscriberConn]struct{})
			}
			b.subs[ch][sub] = struct{}{}
			b.mu.Unlock()
			sub.write(fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, idx+1))
		}
	case "UNSUBSCRIBE":
		for _, ch := range args[1:] {
			b.mu.Lock()
			delete(b.subs[ch], sub)
			b.mu.Unlock()
			sub.write(fmt.Sprintf("*3\r\n$11\r\nunsubscribe\r\n$%d\r\n%s\r\n:0\r\n", len(ch), ch))
		}
	case "PUBLISH":
		if len(args) < 3 {
			sub.write(":0\r\n")
			return true
		}
		ch, payload := args[1], args[2]
		b.mu.Lock()
		targets := make([]*subscriberConn, 0, len(b.subs[ch]))
		for target := range b.subs[ch] {
			targets = append(targets, target)
		}
		b.mu.Unlock()
		frame := fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
		for _, target := range targets {
			target.write(frame)
		}
		sub.write(fmt.Sprintf(":%d\r\n", len(targets)))
	case "QUIT":
		sub.write("+OK\r\n")
		return false
	default:
		sub.write("+OK\r\n")
	}
	return true
}

func readRESPArray(r *bufio.Reader) ([]string, error) {
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(line, "*") {
			continue
		}
		argc, err := strconv.Atoi(strings.TrimSpace(line[1:]))
		if err != nil || argc < 0 {
			return nil, fmt.Errorf("invalid resp array length: %q", line)
		}
		args := make([]string, 0, argc)
		for i := 0; i < argc; i++ {
			hdr, err := r.ReadString('\n')
			if err != nil {
				return nil, err
			}
			size, err := strconv.Atoi(strings.TrimSpace(hdr[1:]))
			if err != nil || size < 0 {
				return nil, fmt.Errorf("invalid resp bulk length: %q", hdr)
			}
			buf := make([]byte, size+2)
			if _, err := io.ReadFull(r, buf); err != nil {
				return nil, err
			}
			args = append(args, string(buf[:size]))
		}
		return args, nil
	}
}
