package pubsubtest

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestBrokerPubSubDropOutageAndStop(t *testing.T) {
	broker := Start(t)
	if broker.Addr() == "" {
		t.Fatal("expected non-empty broker addr")
	}

	ctx := context.Background()
	subClient := redis.NewClient(&redis.Options{Addr: broker.Addr()})
	defer subClient.Close()
	pubClient := redis.NewClient(&redis.Options{Addr: broker.Addr()})
	defer pubClient.Close()

	if err := pubClient.Ping(ctx).Err(); err != nil {
		t.Fatalf("PING failed: %v", err)
	}

	ps := subClient.Subscribe(ctx, "ch:alpha", "ch:beta")
	defer ps.Close()
	if _, err := ps.ReceiveTimeout(ctx, time.Second); err != nil {
		t.Fatalf("subscribe ch:alpha ack: %v", err)
	}
	if _, err := ps.ReceiveTimeout(ctx, time.Second); err != nil {
		t.Fatalf("subscribe ch:beta ack: %v", err)
	}

	// Publish delivers message and returns subscriber count.
	n, err := pubClient.Publish(ctx, "ch:alpha", "tenant-1").Result()
	if err != nil || n != 1 {
		t.Fatalf("Publish(ch:alpha) = (%d, %v), want (1, nil)", n, err)
	}
	msg, err := ps.ReceiveMessage(ctx)
	if err != nil || msg.Channel != "ch:alpha" || msg.Payload != "tenant-1" {
		t.Fatalf("ReceiveMessage = (%+v, %v), want (ch:alpha, tenant-1)", msg, err)
	}

	// Unsubscribe stops delivery on ch:beta.
	if err := ps.Unsubscribe(ctx, "ch:beta"); err != nil {
		t.Fatalf("Unsubscribe(ch:beta): %v", err)
	}
	// Drain unsubscribe confirmation.
	if _, err := ps.ReceiveTimeout(ctx, time.Second); err != nil {
		t.Fatalf("unsubscribe ack: %v", err)
	}
	if n, err := pubClient.Publish(ctx, "ch:beta", "ignored").Result(); err != nil || n != 0 {
		t.Fatalf("Publish(ch:beta after unsub) = (%d, %v), want (0, nil)", n, err)
	}

	// DropSubscribers forcibly disconnects subscribed sockets while keeping broker up.
	broker.DropSubscribers()
	if err := pubClient.Ping(ctx).Err(); err != nil {
		t.Fatalf("PING after DropSubscribers failed: %v", err)
	}

	// SetOutage(true) closes existing sockets and immediately rejects new connections.
	broker.SetOutage(true)
	outageClient := redis.NewClient(&redis.Options{
		Addr:        broker.Addr(),
		DialTimeout: 100 * time.Millisecond,
		ReadTimeout: 100 * time.Millisecond,
		MaxRetries:  -1,
	})
	defer outageClient.Close()
	if err := outageClient.Ping(ctx).Err(); err == nil {
		t.Fatal("expected PING to fail during outage")
	}

	// SetOutage(false) restores service on the same address.
	broker.SetOutage(false)
	if err := outageClient.Ping(ctx).Err(); err != nil {
		t.Fatalf("PING after outage cleared failed: %v", err)
	}

	// Exercise raw protocol commands (inline noise, PUBLISH <3 args, default cmd, QUIT).
	raw, err := net.DialTimeout("tcp", broker.Addr(), time.Second)
	if err != nil {
		t.Fatalf("raw dial: %v", err)
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(2 * time.Second))
	r := bufio.NewReader(raw)
	_, _ = fmt.Fprint(raw, "NOISE\r\n*0\r\n*1\r\n$7\r\nPUBLISH\r\n*2\r\n$6\r\nCLIENT\r\n$4\r\nPING\r\n*1\r\n$4\r\nQUIT\r\n")
	if line, err := r.ReadString('\n'); err != nil || strings.TrimSpace(line) != ":0" {
		t.Fatalf("short PUBLISH reply = (%q, %v), want :0", line, err)
	}
	if line, err := r.ReadString('\n'); err != nil || strings.TrimSpace(line) != "+OK" {
		t.Fatalf("default cmd reply = (%q, %v), want +OK", line, err)
	}
	if line, err := r.ReadString('\n'); err != nil || strings.TrimSpace(line) != "+OK" {
		t.Fatalf("QUIT reply = (%q, %v), want +OK", line, err)
	}

	// Stop is idempotent.
	broker.Stop()
	broker.Stop()
}

func TestReadRESPArrayErrors(t *testing.T) {
	if _, err := readRESPArray(bufio.NewReader(strings.NewReader("*abc\r\n"))); err == nil {
		t.Fatal("expected error for invalid array length")
	}
	if _, err := readRESPArray(bufio.NewReader(strings.NewReader("*1\r\n$bad\r\n"))); err == nil {
		t.Fatal("expected error for invalid bulk length")
	}
	if _, err := readRESPArray(bufio.NewReader(strings.NewReader("*1\r\n$5\r\nhi"))); err == nil {
		t.Fatal("expected error for truncated bulk payload")
	}
}
