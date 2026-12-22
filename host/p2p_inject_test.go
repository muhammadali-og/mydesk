package main

import (
	"context"
	"testing"
	"time"
)

// Anyone can publish to a public broker's topics: records that don't open
// must not end the connection attempt.
func TestSignallingIgnoresInjectedRecords(t *testing.T) {
	key := make([]byte, 32)
	pd := &p2pPending{in: make(chan []byte, 8), broker: &mqttClient{done: make(chan struct{})}}
	host, err := newSecureChannel(mqttSigPipe{pd}, key, key)
	if err != nil {
		t.Fatal(err)
	}
	a, b := newDuplex()
	viewer, _ := newSecureChannel(a, key, key)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := viewer.SendJSON(ctx, map[string]string{"t": "rtc_offer"}); err != nil {
		t.Fatal(err)
	}
	good, _ := b.ReadRecord(ctx)
	bad := append([]byte(nil), good...)
	bad[12] ^= 1
	late := append([]byte(nil), good...)
	late[8] = 9
	for _, r := range [][]byte{bad, late, {recSealed, 1}, good} {
		pd.in <- r
	}
	if inner, data, err := host.Recv(ctx); err != nil || inner != innerJSON || string(data) != `{"t":"rtc_offer"}` {
		t.Fatalf("got %d %q %v", inner, data, err)
	}

	a.WriteRecord(ctx, bad) // a direct channel stays strict
	direct, _ := newSecureChannel(b, key, key)
	if _, _, err := direct.Recv(ctx); err == nil {
		t.Fatal("a broken record on a direct channel must be an error")
	}
}
