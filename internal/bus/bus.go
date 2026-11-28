package bus

import (
	"context"
	"errors"
	"sync"
	"time"
)

// MessageBus is the inbound/outbound message pub/sub surface used by channels,
// cron, the CLI, and the dispatcher. Runtime agent events flow through the
// Dispatcher's own SubscribeRuntimeEvents API and are not part of this bus.
type MessageBus interface {
	PublishInbound(msg InboundMessage)
	PublishOutbound(msg OutboundMessage)
	SendInbound(ctx context.Context, msg InboundMessage) error
	SendOutbound(ctx context.Context, msg OutboundMessage) error
	ConsumeInbound() <-chan InboundMessage
	ConsumeOutbound() <-chan OutboundMessage
	Close()
}

// messageBus implements MessageBus using buffered channels.
type messageBus struct {
	inbound   chan InboundMessage
	outbound  chan OutboundMessage
	mu        sync.RWMutex
	done      chan struct{}
	closeOnce sync.Once
}

// New creates a new MessageBus with the given buffer size for inbound and
// outbound channels.
func New(bufferSize int) MessageBus {
	return &messageBus{
		done:     make(chan struct{}),
		inbound:  make(chan InboundMessage, bufferSize),
		outbound: make(chan OutboundMessage, bufferSize),
	}
}

func (b *messageBus) PublishInbound(msg InboundMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = b.SendInbound(ctx, msg)
}

func (b *messageBus) PublishOutbound(msg OutboundMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = b.SendOutbound(ctx, msg)
}

func (b *messageBus) SendOutbound(ctx context.Context, msg OutboundMessage) error {
	return send(ctx, b, b.outbound, msg)
}

func (b *messageBus) SendInbound(ctx context.Context, msg InboundMessage) error {
	return send(ctx, b, b.inbound, msg)
}

func send[T any](ctx context.Context, b *messageBus, dst chan<- T, msg T) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	select {
	case <-b.done:
		return errors.New("message bus closed")
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.done:
		return errors.New("message bus closed")
	case dst <- msg:
		return nil
	}
}

func (b *messageBus) ConsumeInbound() <-chan InboundMessage   { return b.inbound }
func (b *messageBus) ConsumeOutbound() <-chan OutboundMessage { return b.outbound }

func (b *messageBus) Close() {
	b.closeOnce.Do(func() {
		close(b.done)
		b.mu.Lock()
		defer b.mu.Unlock()
		close(b.inbound)
		close(b.outbound)
	})
}
