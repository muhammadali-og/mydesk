//go:build public

// Checks the free public brokers: go test -tags public -run Public -v .
package main

import (
	"context"
	"testing"
	"time"
)

func TestPublicBrokers(t *testing.T) {
	for _, url := range defaultBrokers {
		t.Run(url, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			start := time.Now()
			c, err := mqttDial(ctx, url, nil, 30*time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer c.Close()
			topic := "mydesk/v1/test/" + mqttRandomID()
			if err := c.Subscribe(ctx, topic); err != nil {
				t.Fatal(err)
			}
			payload := make([]byte, 20000)
			payload[0], payload[19999] = 7, 9
			c.Publish(ctx, topic, payload, false)
			select {
			case m := <-c.Messages():
				if len(m.Payload) != 20000 || m.Payload[19999] != 9 {
					t.Fatalf("bad echo %d bytes", len(m.Payload))
				}
			case <-ctx.Done():
				t.Fatal("no echo")
			}
			t.Logf("OK round trip in %v", time.Since(start).Round(time.Millisecond))
		})
	}
}
