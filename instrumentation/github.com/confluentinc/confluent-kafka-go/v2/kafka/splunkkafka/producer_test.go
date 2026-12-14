// Copyright Splunk Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build cgo && (linux || darwin)

package splunkkafka

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/goleak"
)

func TestNewProducerType(t *testing.T) {
	p, err := NewProducer(&kafka.ConfigMap{})
	require.NoError(t, err)
	t.Cleanup(p.Close)
	assert.IsType(t, &Producer{}, p)
}

func TestNewProducerReturnsError(t *testing.T) {
	// go.batch.producer not being a bool type will cause an error.
	_, err := NewProducer(&kafka.ConfigMap{"go.batch.producer": 1})
	require.Error(t, err)
}

func TestWrapProducerType(t *testing.T) {
	p, err := kafka.NewProducer(&kafka.ConfigMap{})
	require.NoError(t, err)
	wrapped := WrapProducer(p)
	t.Cleanup(wrapped.Close)
	assert.IsType(t, &Producer{}, wrapped)
}

func TestProducerEventsChanCreated(t *testing.T) {
	chSize := 500
	p, err := NewProducer(&kafka.ConfigMap{
		"go.produce.channel.size": chSize,
	})
	require.NoError(t, err)
	t.Cleanup(p.Close)
	assert.NotNil(t, p.ProduceChannel())
	assert.Equal(t, chSize, cap(p.ProduceChannel()))
}

func TestProducerChannelSpan(t *testing.T) {
	sr := make(spanRecorder)
	tp := &fnTracerProvider{
		tracer: func(string, ...trace.TracerOption) trace.Tracer {
			return &fnTracer{start: sr.start}
		},
	}
	prop := propagation.TraceContext{}
	p, err := NewProducer(&kafka.ConfigMap{}, WithTracerProvider(tp), WithPropagator(prop))
	require.NoError(t, err)
	t.Cleanup(p.Close)

	keys := testMessageKeys
	produceChannel := make(chan *kafka.Message, len(keys))
	close(p.produceChannel)
	p.produceChannel = p.traceProduceChannel(produceChannel)

	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{0x01},
		SpanID:  trace.SpanID{0x01},
		Remote:  true,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)

	for _, k := range keys {
		msg := &kafka.Message{
			TopicPartition: kafka.TopicPartition{
				Topic:     &testTopic,
				Partition: 1,
				Offset:    1,
			},
			Key:   []byte(k),
			Value: []byte("value"),
		}
		// Test that context is propagated.
		prop.Inject(ctx, NewMessageCarrier(msg))
		p.ProduceChannel() <- msg
		got := <-produceChannel
		assert.Equal(t, []byte(k), got.Key)
	}

	require.Len(t, sr, 1)
	expectedName := fmt.Sprintf("%s send", testTopic)
	require.Contains(t, sr, expectedName)
	spans := sr.get(expectedName)
	assert.Len(t, spans, len(keys))
	for i, record := range spans {
		assert.Equal(t, sc, record.SpanContext)
		assert.Equal(t, record.SpanConfig.SpanKind(), trace.SpanKindProducer)
		attrs := record.SpanConfig.Attributes()
		assert.Contains(t, attrs, semconv.MessagingSystemKey.String("kafka"))
		assert.Contains(t, attrs, semconv.MessagingDestinationKindTopic)
		assert.Contains(t, attrs, semconv.MessagingDestinationNameKey.String(testTopic))
		assert.Contains(t, attrs, semconv.MessagingMessageIDKey.String("1"))
		assert.Contains(t, attrs, semconv.MessagingKafkaMessageKeyKey.String(keys[i]))
		assert.Contains(t, attrs, semconv.MessagingKafkaDestinationPartitionKey.Int64(1))
	}
}

func TestProduceSpan(t *testing.T) {
	sr := make(spanRecorder)
	tp := &fnTracerProvider{
		tracer: func(string, ...trace.TracerOption) trace.Tracer {
			return &fnTracer{start: sr.start}
		},
	}
	prop := propagation.TraceContext{}
	commonAttr := attribute.String("key", "value")
	p, err := NewProducer(
		&kafka.ConfigMap{},
		WithTracerProvider(tp),
		WithPropagator(prop),
		WithAttributes([]attribute.KeyValue{commonAttr}),
	)
	require.NoError(t, err)
	t.Cleanup(p.Close)

	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{0x01},
		SpanID:  trace.SpanID{0x01},
		Remote:  true,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)

	keys := testMessageKeys
	for _, k := range keys {
		msg := &kafka.Message{
			TopicPartition: kafka.TopicPartition{
				Topic:     &testTopic,
				Partition: 1,
				Offset:    1,
			},
			Key:   []byte(k),
			Value: []byte("value"),
		}
		// Test that context is propagated.
		prop.Inject(ctx, NewMessageCarrier(msg))
		assert.NoError(t, p.Produce(msg, nil))
	}

	require.Len(t, sr, 1)
	expectedName := fmt.Sprintf("%s send", testTopic)
	require.Contains(t, sr, expectedName)
	spans := sr.get(expectedName)
	assert.Len(t, spans, len(keys))
	for i, record := range spans {
		assert.Equal(t, sc, record.SpanContext)
		assert.Equal(t, record.SpanConfig.SpanKind(), trace.SpanKindProducer)
		attrs := record.SpanConfig.Attributes()
		assert.Contains(t, attrs, semconv.MessagingSystemKey.String("kafka"))
		assert.Contains(t, attrs, commonAttr)
		assert.Contains(t, attrs, semconv.MessagingDestinationKindTopic)
		assert.Contains(t, attrs, semconv.MessagingDestinationNameKey.String(testTopic))
		assert.Contains(t, attrs, semconv.MessagingMessageIDKey.String("1"))
		assert.Contains(t, attrs, semconv.MessagingKafkaMessageKeyKey.String(keys[i]))
		assert.Contains(t, attrs, semconv.MessagingKafkaDestinationPartitionKey.Int64(1))
	}
}

func TestProduceErrorWithDeliveryChannel(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	p, err := NewProducer(&kafka.ConfigMap{"message.max.bytes": 1000}, WithTracerProvider(tp))
	require.NoError(t, err)
	t.Cleanup(p.Close)

	// Any goroutine left behind by Produce must show up as a leak while the
	// producer is still open.
	opt := goleak.IgnoreCurrent()

	// The message is larger than message.max.bytes, so Produce fails
	// right away and nothing is ever sent on the delivery channel.
	msg := &kafka.Message{
		TopicPartition: kafka.TopicPartition{
			Topic:     &testTopic,
			Partition: kafka.PartitionAny,
		},
		Value: make([]byte, 2000),
	}
	err = p.Produce(msg, make(chan kafka.Event, 1))
	require.Error(t, err)

	// The span is ended before Produce returns, no waiting needed.
	ended := sr.Ended()
	require.Len(t, ended, 1)
	span := ended[0]
	assert.Equal(t, codes.Error, span.Status().Code)
	assert.Equal(t, err.Error(), span.Status().Description)

	goleak.VerifyNone(t, opt)
}

// closeOnEnd is a span processor that runs fn when a span ends.
type closeOnEnd struct{ fn func() }

func (closeOnEnd) OnStart(context.Context, sdktrace.ReadWriteSpan) {}
func (c closeOnEnd) OnEnd(sdktrace.ReadOnlySpan)                   { c.fn() }
func (closeOnEnd) Shutdown(context.Context) error                  { return nil }
func (closeOnEnd) ForceFlush(context.Context) error                { return nil }

func TestProduceErrorWithDeliveryChannelCloseInOnEnd(t *testing.T) {
	var (
		p    *Producer
		once sync.Once
	)
	closeProducer := func() { once.Do(p.Close) }
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(closeOnEnd{fn: closeProducer}))

	var err error
	p, err = NewProducer(&kafka.ConfigMap{"message.max.bytes": 1000}, WithTracerProvider(tp))
	require.NoError(t, err)

	msg := &kafka.Message{
		TopicPartition: kafka.TopicPartition{
			Topic:     &testTopic,
			Partition: kafka.PartitionAny,
		},
		Value: make([]byte, 2000),
	}

	done := make(chan error, 1)
	go func() { done <- p.Produce(msg, make(chan kafka.Event, 1)) }()

	select {
	case err := <-done:
		require.Error(t, err)
		closeProducer()
	case <-time.After(5 * time.Second):
		// No cleanup here, Close would block on the deadlocked Produce.
		t.Fatal("Produce deadlocked: Close called from OnEnd waits on the delivery slot Produce still holds")
	}
}

func TestProduceInvalidMessage(t *testing.T) {
	sr := make(spanRecorder)
	tp := &fnTracerProvider{
		tracer: func(string, ...trace.TracerOption) trace.Tracer {
			return &fnTracer{start: sr.start}
		},
	}
	p, err := NewProducer(&kafka.ConfigMap{}, WithTracerProvider(tp))
	require.NoError(t, err)
	t.Cleanup(p.Close)

	tests := []struct {
		name string
		msg  *kafka.Message
	}{
		{name: "nil message", msg: nil},
		{name: "nil topic", msg: &kafka.Message{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The wrapped producer rejects these messages with an error, the
			// instrumented one must do the same instead of panicking.
			var err error
			require.NotPanics(t, func() { err = p.Produce(tt.msg, nil) })
			var kerr kafka.Error
			require.ErrorAs(t, err, &kerr)
			assert.Equal(t, kafka.ErrInvalidArg, kerr.Code())
		})
	}
	assert.Empty(t, sr)
}
