package host

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/aymanbagabas/go-pty"
)

// blockingPty accepts one write and then stops reading, like an agent that
// never consumes stdin. Close releases the blocked write.
type blockingPty struct {
	started   chan struct{}
	release   chan struct{}
	once      sync.Once
	closeOnce sync.Once
}

func (p *blockingPty) Write(data []byte) (int, error) {
	p.once.Do(func() { close(p.started) })
	<-p.release
	return len(data), nil
}

func (p *blockingPty) Read([]byte) (int, error) { return 0, io.EOF }
func (p *blockingPty) Close() error {
	p.closeOnce.Do(func() { close(p.release) })
	return nil
}
func (p *blockingPty) Name() string          { return "blocking-pty" }
func (p *blockingPty) Fd() uintptr           { return 0 }
func (p *blockingPty) Resize(int, int) error { return nil }
func (p *blockingPty) Command(string, ...string) *pty.Cmd {
	return nil
}
func (p *blockingPty) CommandContext(context.Context, string, ...string) *pty.Cmd {
	return nil
}

func TestRunInputQueueIsBoundedAndStopDoesNotBlock(t *testing.T) {
	p := &blockingPty{started: make(chan struct{}), release: make(chan struct{})}
	r := &Run{pty: p}
	t.Cleanup(func() {
		r.closePTY()
		r.stopWriter()
	})

	if _, err := r.Write(make([]byte, inputQueueBytes)); err != nil {
		t.Fatalf("first write was rejected: %v", err)
	}
	select {
	case <-p.started:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not reach the pty")
	}

	// The writer is blocked and the byte budget is full: another write must
	// fail immediately instead of blocking the daemon.
	if _, err := r.Write([]byte("x")); !errors.Is(err, errInputQueueFull) {
		t.Fatalf("second write error = %v, want %v", err, errInputQueueFull)
	}

	done := make(chan struct{})
	go func() {
		r.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop blocked on a full input queue")
	}
}
