// Package upload defines the chunk and receipt format shared by Finder clients.
package upload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

const ChunkSize = 4 << 20

var (
	ErrRange  = errors.New("chunk does not match the declared input range")
	ErrPrefix = errors.New("uploaded prefix does not match its receipts")
)

type Chunk struct {
	Offset int64
	Size   int64
	SHA256 string
}

// Describe accepts a full block, the last short block, or an empty file at
// offset zero. A receipt always starts at a client block boundary.
func Describe(size, offset int64, body []byte) (Chunk, error) {
	n := int64(len(body))
	if size < 0 || offset < 0 || offset > size || offset%ChunkSize != 0 ||
		n != min(int64(ChunkSize), size-offset) || n == 0 && size != 0 {
		return Chunk{}, ErrRange
	}
	digest := sha256.Sum256(body)
	return Chunk{Offset: offset, Size: n, SHA256: hex.EncodeToString(digest[:])}, nil
}

// Verify checks the committed prefix, including exact boundaries and content.
// Bytes after prefix can be left by an interrupted transaction and are not
// part of the acknowledgement. Callers truncate them before resuming.
func Verify(ctx context.Context, file io.ReaderAt, size, prefix int64, receipts []Chunk) error {
	if prefix < 0 || prefix > size {
		return ErrPrefix
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	buf := make([]byte, min(int64(ChunkSize), prefix))
	var expected int64
	for _, receipt := range receipts {
		length := min(int64(ChunkSize), size-expected)
		if length <= 0 || receipt.Offset != expected || receipt.Size != length || length > prefix-expected {
			return ErrPrefix
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := file.ReadAt(buf[:length], expected)
		if int64(n) != length || err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("%w at offset %d", ErrPrefix, expected)
		}
		digest := sha256.Sum256(buf[:length])
		if hex.EncodeToString(digest[:]) != receipt.SHA256 {
			return fmt.Errorf("%w at offset %d", ErrPrefix, expected)
		}
		expected += length
	}
	if expected != prefix {
		return ErrPrefix
	}
	return ctx.Err()
}
