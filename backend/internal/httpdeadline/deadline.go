// Package httpdeadline bounds HTTP I/O while letting active file transfers continue.
package httpdeadline

import (
	"io"
	"net/http"
	"time"
)

const (
	short = 30 * time.Second
	idle  = time.Minute
)

// Short bounds I/O for ordinary requests, including initial auth and routing.
// Only the handler that starts a transfer can extend its deadlines.
func Short(w http.ResponseWriter, r *http.Request) {
	controller := http.NewResponseController(w)
	deadline := time.Now().Add(short)
	if r.Body != nil && r.Body != http.NoBody {
		_ = controller.SetReadDeadline(deadline)
	}
	_ = controller.SetWriteDeadline(deadline)
}

type uploadReader struct {
	io.Reader
	controller *http.ResponseController
}

// Upload allows a request body to take longer than a short request. A body
// stalled on its first byte or between reads still times out. Finish resets
// the write deadline for the subsequent upload commit and short reply.
func Upload(w http.ResponseWriter, body io.Reader) (reader io.Reader, finish func()) {
	r := uploadReader{Reader: body, controller: http.NewResponseController(w)}
	r.advance()
	return r, func() { _ = r.controller.SetWriteDeadline(time.Now().Add(short)) }
}

func (r uploadReader) advance() {
	deadline := time.Now().Add(idle)
	_ = r.controller.SetReadDeadline(deadline)
	// Let an idle read expire before the write timer, so the server can
	// send the bounded error response even when the timer is per HTTP/2 stream.
	_ = r.controller.SetWriteDeadline(deadline.Add(short))
}

func (r uploadReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 && err == nil {
		r.advance()
	}
	return n, err
}

type downloadWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
}

// Download gives each blocked response write one idle window. Wrapping only
// at the byte-serving boundary keeps auth, thumbnail generation and handlers
// returning JSON on their original short deadline.
func Download(w http.ResponseWriter) http.ResponseWriter {
	d := downloadWriter{ResponseWriter: w, controller: http.NewResponseController(w)}
	d.advance()
	return d
}

func (w downloadWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w downloadWriter) advance() {
	_ = w.controller.SetWriteDeadline(time.Now().Add(idle))
}

func (w downloadWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 && err == nil {
		w.advance()
	}
	return n, err
}
