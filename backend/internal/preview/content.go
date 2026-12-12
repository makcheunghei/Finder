// Package preview serves representations of already-authorized, opened files.
package preview

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"

	"finder.local/backend/internal/httpdeadline"
)

const (
	maxImageBytes  = 32 << 20
	maxImagePixels = 16_000_000
)

var ErrNoThumbnail = errors.New("thumbnail unavailable")

// ETag identifies both the opened generation and the selected representation.
func ETag(generation, representation string) string {
	digest := sha256.Sum256([]byte(generation + "\x00" + representation))
	return `"` + base64.RawURLEncoding.EncodeToString(digest[:]) + `"`
}

func MIME(name string, file io.ReaderAt) string {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".md", ".markdown", ".html", ".htm", ".xhtml", ".js", ".mjs", ".css":
		// The text preview consumes these as text. Never serve them as a
		// same-origin document or script through a file view URL.
		return "text/plain; charset=utf-8"
	case ".m4a":
		return "audio/mp4"
	case ".mov":
		return "video/quicktime"
	case ".mkv":
		return "video/x-matroska"
	}
	if mediaType := mime.TypeByExtension(ext); mediaType != "" {
		return mediaType
	}
	var probe [512]byte
	n, _ := file.ReadAt(probe[:], 0)
	contentType := http.DetectContentType(probe[:n])
	if strings.HasPrefix(contentType, "text/html") {
		return "text/plain; charset=utf-8"
	}
	return contentType
}

// Serve sets representation headers before ServeContent handles HEAD, validators
// and Range. A section reader limits any transfer to the size of the opened file.
func Serve(w http.ResponseWriter, r *http.Request, name, mediaType, etag string,
	modified time.Time, data io.ReaderAt, size int64, attachment bool,
) {
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Content-Type", mediaType)
	h.Set("Cache-Control", "private, no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	if attachment {
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	http.ServeContent(httpdeadline.Download(w), r, name, modified, io.NewSectionReader(data, 0, size))
}

// Thumbnail decodes a bounded raster image and renders a PNG in memory.
func Thumbnail(file io.ReaderAt, size int64, edge int) ([]byte, error) {
	if size <= 0 || size > maxImageBytes {
		return nil, ErrNoThumbnail
	}
	reader := io.NewSectionReader(file, 0, size)
	config, _, err := image.DecodeConfig(reader)
	if err != nil || config.Width < 1 || config.Height < 1 || config.Width > maxImagePixels/config.Height {
		return nil, ErrNoThumbnail
	}
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	source, _, err := image.Decode(reader)
	if err != nil {
		return nil, ErrNoThumbnail
	}
	if edge > 0 && max(config.Width, config.Height) > edge {
		bounds := source.Bounds()
		longest := max(bounds.Dx(), bounds.Dy())
		width := max(1, int(int64(bounds.Dx())*int64(edge)/int64(longest)))
		height := max(1, int(int64(bounds.Dy())*int64(edge)/int64(longest)))
		scaled := image.NewNRGBA(image.Rect(0, 0, width, height))
		for y := range height {
			sy := bounds.Min.Y + int(int64(y)*int64(bounds.Dy())/int64(height))
			for x := range width {
				sx := bounds.Min.X + int(int64(x)*int64(bounds.Dx())/int64(width))
				scaled.Set(x, y, source.At(sx, sy))
			}
		}
		source = scaled
	}
	var output bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := encoder.Encode(&output, source); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}
