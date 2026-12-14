package tts

import (
	"errors"
	"testing"
)

func TestFrameBufferEmitsFixedFramesAndPadsTail(t *testing.T) {
	frames := newFrameBuffer(4)
	var got [][]float32
	emit := func(frame []float32) error {
		got = append(got, append([]float32(nil), frame...))
		return nil
	}
	input := []float32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	if err := frames.Write(input, emit); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("frames after write = %d, want 2", len(got))
	}
	if err := frames.Flush(emit); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("frames after flush = %d, want 3", len(got))
	}
	want := []float32{9, 10, 0, 0}
	for i, value := range want {
		if got[2][i] != value {
			t.Fatalf("tail frame = %#v, want %#v", got[2], want)
		}
	}
}

func TestFrameBufferFlushEmpty(t *testing.T) {
	frames := newFrameBuffer(4)
	called := false
	if err := frames.Flush(func([]float32) error { called = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("empty flush emitted a frame")
	}
}

func TestFrameBufferStopsOnSinkError(t *testing.T) {
	frames := newFrameBuffer(2)
	want := errors.New("stop")
	if err := frames.Write([]float32{1, 2, 3, 4}, func([]float32) error { return want }); !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}
