package bus

import (
	"context"
	"testing"
)

func TestShutdownDuringDisplayKeepsReceiversResult(t *testing.T) {
	receipt := NewDeliveryReceipt()
	started, release := make(chan struct{}), make(chan struct{})
	go receipt.Receive(func() error { close(started); <-release; return nil })
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result := make(chan error, 1)
	go func() { result <- receipt.Wait(ctx) }()
	close(release)
	if err := <-result; err != nil {
		t.Fatalf("lost the in-progress acknowledgment: %v", err)
	}
	receipt.Receive(func() error { t.Error("displayed a confirmed message again"); return nil })
}
