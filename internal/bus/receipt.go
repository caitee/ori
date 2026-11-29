package bus

import (
	"context"
	"sync"
)

// DeliveryReceipt coordinates a queued local delivery with its sender's shutdown.
type DeliveryReceipt struct {
	once sync.Once
	done chan struct{}
	err  error
}

// NewDeliveryReceipt creates a receipt for one local handoff.
func NewDeliveryReceipt() *DeliveryReceipt { return &DeliveryReceipt{done: make(chan struct{})} }

// Receive displays or rejects the message unless the sender has already withdrawn it.
// The sender sees acceptance only after the callback finishes displaying the message.
func (r *DeliveryReceipt) Receive(display func() error) {
	r.once.Do(func() { r.err = display(); close(r.done) })
}

// Wait returns the receiver's result, or withdraws an unclaimed message upon cancellation.
func (r *DeliveryReceipt) Wait(ctx context.Context) error {
	select {
	case <-r.done:
	case <-ctx.Done():
		r.Receive(ctx.Err)
	}
	return r.err
}
