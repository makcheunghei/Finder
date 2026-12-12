package upload

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestChunkReceiptsVerifyCommittedPrefix(t *testing.T) {
	full := bytes.Repeat([]byte{11}, ChunkSize)
	tail := []byte("finder")
	size := int64(len(full) + len(tail))
	first, err := Describe(size, 0, full)
	if err != nil {
		t.Fatal(err)
	}
	last, err := Describe(size, ChunkSize, tail)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Describe(size, 0, tail); !errors.Is(err, ErrRange) {
		t.Fatalf("short intermediate chunk: %v", err)
	}
	if _, err := Describe(size, size, nil); !errors.Is(err, ErrRange) {
		t.Fatalf("unexpected empty chunk: %v", err)
	}
	if _, err := Describe(0, 0, nil); err != nil {
		t.Fatalf("zero byte input: %v", err)
	}
	data := append(full, tail...)
	if err := Verify(t.Context(), bytes.NewReader(data), size, size, []Chunk{first, last}); err != nil {
		t.Fatal(err)
	}
	data[len(full)]++
	if err := Verify(t.Context(), bytes.NewReader(data), size, ChunkSize, []Chunk{first}); err != nil {
		t.Fatalf("uncommitted tail changed acknowledged prefix: %v", err)
	}
	if err := Verify(t.Context(), bytes.NewReader(data), size, size, []Chunk{first, last}); !errors.Is(err, ErrPrefix) {
		t.Fatalf("changed committed tail: %v", err)
	}
	if err := Verify(t.Context(), bytes.NewReader(data), size, size, []Chunk{last}); !errors.Is(err, ErrPrefix) {
		t.Fatalf("missing first receipt: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Verify(ctx, bytes.NewReader(data), size, size, []Chunk{first, last}); !errors.Is(err, context.Canceled) {
		t.Fatalf("verification ignored cancellation: %v", err)
	}
}
