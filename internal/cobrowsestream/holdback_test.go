package cobrowsestream

import (
	"bytes"
	"errors"
	"reflect"
	"runtime"
	"testing"
	"time"
)

func TestFrameHoldbackDelaysAndOwnsFrames(t *testing.T) {
	var buffer frameHoldback
	start := time.Unix(0, 0)
	frame := []byte("first")
	if err := buffer.push(start, frame); err != nil {
		t.Fatal(err)
	}
	frame[0] = 'X'
	if err := buffer.push(start.Add(500*time.Millisecond), []byte("second")); err != nil {
		t.Fatal(err)
	}
	var encoded []string
	encode := func(data []byte) error {
		encoded = append(encoded, string(data))
		return nil
	}
	if err := buffer.flush(start.Add(1999*time.Millisecond), encode); err != nil {
		t.Fatal(err)
	}
	if len(encoded) != 0 {
		t.Fatalf("encoded before hold-back expired: %v", encoded)
	}
	if err := buffer.flush(start.Add(2*time.Second), encode); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(encoded, []string{"first"}) {
		t.Fatalf("encoded at two seconds: %v", encoded)
	}
	if err := buffer.flush(start.Add(2500*time.Millisecond), encode); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(encoded, []string{"first", "second"}) {
		t.Fatalf("encoded out of order: %v", encoded)
	}
}

func TestFrameHoldbackPauseDropsPendingFrames(t *testing.T) {
	var buffer frameHoldback
	start := time.Unix(0, 0)
	if err := buffer.push(start, []byte("before pause")); err != nil {
		t.Fatal(err)
	}
	buffer.pause()
	if err := buffer.push(start.Add(time.Second), []byte("during pause")); !errors.Is(err, errHoldbackPaused) {
		t.Fatalf("push during pause: %v", err)
	}
	buffer.resume()
	if err := buffer.push(start.Add(3*time.Second), []byte("after resume")); err != nil {
		t.Fatal(err)
	}
	var encoded []string
	if err := buffer.flush(start.Add(5*time.Second), func(data []byte) error {
		encoded = append(encoded, string(data))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(encoded, []string{"after resume"}) {
		t.Fatalf("pause retained frames: %v", encoded)
	}
}

func TestFrameHoldbackFailuresPauseAndDrop(t *testing.T) {
	start := time.Unix(0, 0)
	tests := []struct {
		name string
		fail func(*frameHoldback) error
		want error
	}{
		{"invalid frame", func(b *frameHoldback) error { return b.push(start, nil) }, errHoldbackInvalid},
		{"out of order", func(b *frameHoldback) error { return b.push(start.Add(-time.Second), []byte("old")) }, errHoldbackInvalid},
		{"overflow", func(b *frameHoldback) error {
			return b.push(start.Add(time.Second), bytes.Repeat([]byte("x"), maxHoldbackBytes))
		}, errHoldbackOverflow},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var buffer frameHoldback
			if err := buffer.push(start, []byte("pending")); err != nil {
				t.Fatal(err)
			}
			if err := test.fail(&buffer); !errors.Is(err, test.want) {
				t.Fatalf("failure = %v, want %v", err, test.want)
			}
			if err := buffer.flush(start.Add(5*time.Second), func([]byte) error {
				t.Fatal("frame reached encoder after failure")
				return nil
			}); !errors.Is(err, errHoldbackPaused) {
				t.Fatalf("flush after failure: %v", err)
			}
		})
	}
}

func TestFrameHoldbackEncoderErrorPauses(t *testing.T) {
	var buffer frameHoldback
	start := time.Unix(0, 0)
	if err := buffer.push(start, []byte("pending")); err != nil {
		t.Fatal(err)
	}
	want := errors.New("encoder failed")
	if err := buffer.flush(start.Add(2*time.Second), func([]byte) error { return want }); !errors.Is(err, want) {
		t.Fatalf("encoder error = %v, want %v", err, want)
	}
	if err := buffer.push(start.Add(3*time.Second), []byte("later")); !errors.Is(err, errHoldbackPaused) {
		t.Fatalf("push after encoder error: %v", err)
	}
}

func TestFrameHoldbackPauseInterruptsDrain(t *testing.T) {
	var buffer frameHoldback
	start := time.Unix(0, 0)
	for _, frame := range []string{"first", "second"} {
		if err := buffer.push(start, []byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	drained := make(chan error, 1)
	var encoded []string
	go func() {
		drained <- buffer.flush(start.Add(2*time.Second), func(data []byte) error {
			encoded = append(encoded, string(data))
			if len(encoded) == 1 {
				close(entered)
				<-release
			}
			return nil
		})
	}()
	<-entered
	paused := make(chan struct{})
	go func() {
		buffer.pause()
		close(paused)
	}()
	deadline := time.After(time.Second)
	for !buffer.pauseRequested.Load() {
		select {
		case <-deadline:
			close(release)
			t.Fatal("pause was not signaled")
		default:
			runtime.Gosched()
		}
	}
	close(release)
	if err := <-drained; !errors.Is(err, errHoldbackPaused) {
		t.Fatalf("drain after pause: %v", err)
	}
	<-paused
	if !reflect.DeepEqual(encoded, []string{"first"}) {
		t.Fatalf("encoded after pause signal: %v", encoded)
	}
}
