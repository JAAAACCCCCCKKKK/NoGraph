package events

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	// dialTimeout bounds connecting to the broker, so a relay pass against a
	// black-holed address fails rather than hanging.
	dialTimeout = 5 * time.Second
	// heartbeat is how often the connection proves it is alive, which is what
	// notices a broker that vanished without closing the socket.
	heartbeat = 10 * time.Second
)

// AMQPPublisher publishes to Exchange on a RabbitMQ broker, with publisher
// confirms: Publish returns only once the broker has acknowledged the
// message.
//
// It connects on first use and reconnects after any failure, so the broker
// need not be up when the service starts and may come and go while it runs.
// Safe for concurrent use; publishes are serialised.
type AMQPPublisher struct {
	url string

	mu   sync.Mutex
	conn *amqp.Connection
	ch   *amqp.Channel
}

// NewAMQPPublisher validates url and returns a publisher for it. It does not
// connect: a malformed URL is a configuration error worth failing startup
// over, while an unreachable broker is a condition the outbox exists to ride
// out.
func NewAMQPPublisher(url string) (*AMQPPublisher, error) {
	if _, err := amqp.ParseURI(url); err != nil {
		return nil, fmt.Errorf("parsing AMQP_URL: %w", err)
	}
	return &AMQPPublisher{url: url}, nil
}

// Publish sends body to Exchange under routingKey and waits for the broker to
// confirm it.
//
// The message is persistent, so it survives a broker restart in any durable
// queue bound for it. It is not mandatory: with no queue bound the broker
// confirms and drops it, which is right - an event nobody is subscribed to
// has nobody to act on it.
func (p *AMQPPublisher) Publish(ctx context.Context, routingKey string, body []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	ch, err := p.channel()
	if err != nil {
		return err
	}

	confirmation, err := ch.PublishWithDeferredConfirmWithContext(ctx, Exchange, routingKey, false, false, amqp.Publishing{
		ContentType:  "application/x-protobuf",
		DeliveryMode: amqp.Persistent,
		Timestamp:    time.Now(),
		Body:         body,
	})
	if err != nil {
		p.reset()
		return fmt.Errorf("publishing %s: %w", routingKey, err)
	}

	acked, err := confirmation.WaitContext(ctx)
	if err != nil {
		// The connection's state is unknown; start the next publish clean.
		p.reset()
		return fmt.Errorf("awaiting confirmation of %s: %w", routingKey, err)
	}
	if !acked {
		return fmt.Errorf("broker refused %s", routingKey)
	}
	return nil
}

// channel returns the open channel, connecting first if there is none or the
// last one died. The caller holds p.mu.
func (p *AMQPPublisher) channel() (*amqp.Channel, error) {
	if p.ch != nil && !p.ch.IsClosed() {
		return p.ch, nil
	}
	p.reset()

	conn, err := amqp.DialConfig(p.url, amqp.Config{
		Heartbeat: heartbeat,
		Locale:    "en_US",
		Dial:      amqp.DefaultDial(dialTimeout),
	})
	if err != nil {
		return nil, fmt.Errorf("connecting to the broker: %w", err)
	}

	ch, err := conn.Channel()
	if err == nil {
		err = ch.Confirm(false)
	}
	if err == nil {
		// Durable, so the exchange outlives a broker restart. Subscribers
		// declare it too, identically: whichever side starts first creates
		// it.
		err = ch.ExchangeDeclare(Exchange, amqp.ExchangeTopic, true, false, false, false, nil)
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("preparing the broker channel: %w", err)
	}

	p.conn, p.ch = conn, ch
	return ch, nil
}

// reset drops the connection, if any. The caller holds p.mu.
func (p *AMQPPublisher) reset() {
	if p.conn != nil {
		_ = p.conn.Close()
	}
	p.conn, p.ch = nil, nil
}

// Close closes the connection to the broker. The publisher reconnects if it
// is used again.
func (p *AMQPPublisher) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.conn == nil {
		return nil
	}
	err := p.conn.Close()
	p.conn, p.ch = nil, nil
	if errors.Is(err, amqp.ErrClosed) {
		return nil
	}
	return err
}
