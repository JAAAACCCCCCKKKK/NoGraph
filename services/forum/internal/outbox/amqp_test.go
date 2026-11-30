package outbox

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// amqpEnvVar names a real RabbitMQ for the tests that publish to one. Like
// the database tests they skip when it is unset, and CI treats a skip as a
// failure.
//
//	TEST_AMQP_URL=amqp://guest:guest@127.0.0.1:5672/
const amqpEnvVar = "TEST_AMQP_URL"

func brokerURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv(amqpEnvVar)
	if url == "" {
		t.Skipf("%s is not set; skipping broker-backed test", amqpEnvVar)
	}
	return url
}

// subscribe binds a throwaway queue to Exchange the way a subscriber would,
// and returns what arrives on it.
func subscribe(t *testing.T, url, bindingKey string) <-chan amqp.Delivery {
	t.Helper()

	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatalf("connecting to the broker: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ch, err := conn.Channel()
	if err != nil {
		t.Fatalf("opening a channel: %v", err)
	}
	if err := ch.ExchangeDeclare(Exchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		t.Fatalf("declaring the exchange: %v", err)
	}
	queue, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatalf("declaring a queue: %v", err)
	}
	if err := ch.QueueBind(queue.Name, bindingKey, Exchange, false, nil); err != nil {
		t.Fatalf("binding the queue: %v", err)
	}
	deliveries, err := ch.Consume(queue.Name, "", true, true, false, false, nil)
	if err != nil {
		t.Fatalf("subscribing: %v", err)
	}
	return deliveries
}

func receive(t *testing.T, deliveries <-chan amqp.Delivery) amqp.Delivery {
	t.Helper()
	select {
	case delivery := <-deliveries:
		return delivery
	case <-time.After(5 * time.Second):
		t.Fatal("no message arrived")
		return amqp.Delivery{}
	}
}

func newPublisher(t *testing.T, url string) *AMQPPublisher {
	t.Helper()
	p, err := NewAMQPPublisher(url)
	if err != nil {
		t.Fatalf("NewAMQPPublisher: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestNewAMQPPublisherRejectsAMalformedURL(t *testing.T) {
	if _, err := NewAMQPPublisher("not-a-url"); err == nil {
		t.Fatal("a malformed URL was accepted")
	}
}

// The broker being away is the condition the outbox rides out, so it has to
// surface as an error from Publish rather than from the constructor.
func TestAMQPPublisherReportsAnUnreachableBroker(t *testing.T) {
	// Nothing listens on port 1.
	p, err := NewAMQPPublisher("amqp://guest:guest@127.0.0.1:1/")
	if err != nil {
		t.Fatalf("an unreachable broker failed construction: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.Publish(ctx, "id", "notification.forum.reply", []byte("x")); err == nil {
		t.Fatal("publishing to an unreachable broker succeeded")
	}
	if err := p.Close(); err != nil {
		t.Errorf("closing a publisher that never connected: %v", err)
	}
}

func TestAMQPPublisherDeliversToABoundQueue(t *testing.T) {
	url := brokerURL(t)
	deliveries := subscribe(t, url, "notification.test.delivers")
	p := newPublisher(t, url)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The key is unique to this test, so a message left by another one
	// cannot be mistaken for it.
	if err := p.Publish(ctx, "event-1", "notification.test.delivers", []byte("payload")); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	got := receive(t, deliveries)
	if got.RoutingKey != "notification.test.delivers" || string(got.Body) != "payload" {
		t.Errorf("received %q on %q", got.Body, got.RoutingKey)
	}
	if got.Exchange != Exchange {
		t.Errorf("arrived through exchange %q, want %q", got.Exchange, Exchange)
	}
	if got.DeliveryMode != amqp.Persistent {
		t.Errorf("delivery mode = %d, want persistent", got.DeliveryMode)
	}
	if got.ContentType != "application/x-protobuf" {
		t.Errorf("content type = %q", got.ContentType)
	}
	if got.MessageId != "event-1" {
		t.Errorf("message id = %q, want the event id", got.MessageId)
	}
}

// Unlike auth's token events, a notification nobody is bound to take is a
// failure: the broker would confirm it and drop it, losing a notification
// that chat's queue - not declared yet - would have stored. It must come back
// as ErrUnroutable so the relay keeps it, and must not upset the next publish.
func TestAMQPPublisherRefusesAMessageNobodyIsBoundFor(t *testing.T) {
	url := brokerURL(t)
	deliveries := subscribe(t, url, "notification.test.bound")
	p := newPublisher(t, url)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for range 2 {
		if err := p.Publish(ctx, "lost", "notification.test.nobody", []byte("x")); !errors.Is(err, ErrUnroutable) {
			t.Fatalf("Publish with no bound queue = %v, want ErrUnroutable", err)
		}
	}

	if err := p.Publish(ctx, "kept", "notification.test.bound", []byte("y")); err != nil {
		t.Fatalf("Publish to a bound queue after a returned one: %v", err)
	}
	if got := receive(t, deliveries); got.MessageId != "kept" {
		t.Errorf("received %q", got.MessageId)
	}
}

func TestAMQPPublisherReconnectsAfterLosingItsConnection(t *testing.T) {
	url := brokerURL(t)
	deliveries := subscribe(t, url, "notification.test.reconnects")
	p := newPublisher(t, url)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := p.Publish(ctx, "before", "notification.test.reconnects", []byte("before")); err != nil {
		t.Fatalf("first Publish: %v", err)
	}
	receive(t, deliveries)

	// Drop the connection underneath the publisher, as a broker restart
	// would.
	p.mu.Lock()
	_ = p.conn.Close()
	p.mu.Unlock()

	if err := p.Publish(ctx, "after", "notification.test.reconnects", []byte("after")); err != nil {
		t.Fatalf("Publish after the connection was lost: %v", err)
	}
	if got := receive(t, deliveries); string(got.Body) != "after" {
		t.Errorf("received %q after reconnecting", got.Body)
	}

	if err := p.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

// A publish whose context has run out must fail, not hang, and must leave the
// publisher usable.
func TestAMQPPublisherHonoursACancelledContext(t *testing.T) {
	url := brokerURL(t)
	subscribe(t, url, "notification.test.cancel")
	p := newPublisher(t, url)

	// Connect first, so the cancelled publish below fails at the publish and
	// not at the dial.
	warm, cancelWarm := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelWarm()
	if err := p.Publish(warm, "warm", "notification.test.cancel", []byte("x")); err != nil {
		t.Fatalf("warm-up Publish: %v", err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Publish(cancelled, "cancelled", "notification.test.cancel", []byte("x")); err == nil {
		t.Fatal("a publish with a cancelled context succeeded")
	}

	if err := p.Publish(warm, "after", "notification.test.cancel", []byte("x")); err != nil {
		t.Fatalf("Publish after a cancelled one: %v", err)
	}
}
