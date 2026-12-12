package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"finder.local/backend/internal/jobs"
	"finder.local/backend/internal/upload"
)

// Small TCP buffers force backpressure through ServeContent, so the test
// measures the handler's lifetime as well as the client's paced read time.
type deadlineTestListener struct{ net.Listener }

func (l deadlineTestListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if err := conn.(*net.TCPConn).SetWriteBuffer(16 << 10); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

type deadlineTestWriter struct {
	http.ResponseWriter
}

func (w deadlineTestWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w deadlineTestWriter) SetReadDeadline(deadline time.Time) error {
	timeout := 180 * time.Millisecond
	if time.Until(deadline) > 45*time.Second {
		timeout = 450 * time.Millisecond
	}
	return http.NewResponseController(w.ResponseWriter).SetReadDeadline(time.Now().Add(timeout))
}

func (w deadlineTestWriter) SetWriteDeadline(deadline time.Time) error {
	timeout := 2 * time.Second
	remaining := time.Until(deadline)
	if remaining > 45*time.Second && remaining < 75*time.Second {
		timeout = 450 * time.Millisecond
	}
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(timeout))
}

func deadlineTestServer(t *testing.T, handler http.Handler, accelerate bool) (*httptest.Server, <-chan time.Duration) {
	t.Helper()
	finished := make(chan time.Duration, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if accelerate {
			w = deadlineTestWriter{ResponseWriter: w}
		}
		started := time.Now()
		handler.ServeHTTP(w, r)
		finished <- time.Since(started)
	}))
	server.Listener = deadlineTestListener{server.Listener}
	server.Config.ReadHeaderTimeout = 5 * time.Second
	server.Config.IdleTimeout = time.Minute
	server.Start()
	t.Cleanup(server.Close)
	return server, finished
}

func deadlineTestDial(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if err := conn.(*net.TCPConn).SetReadBuffer(32 << 10); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func deadlineTestRequest(t *testing.T, server *httptest.Server, method, route string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, server.URL+route, body)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func awaitDeadlineHandler(t *testing.T, finished <-chan time.Duration) time.Duration {
	t.Helper()
	select {
	case elapsed := <-finished:
		return elapsed
	case <-time.After(3 * time.Second):
		t.Fatal("server handler remained occupied")
		return 0
	}
}

func TestHTTPDeadlineStalls(t *testing.T) {
	f := newUploadFixture(t)
	hash := fixtureUploadShare(t, f, 4<<20).Hash
	job := f.submit("second", jobs.Request{Kind: "upload", Items: []jobs.Item{uploadTestFile("/idle.bin", 4)}})
	mobile := uploadJobsRoute + "/" + job.ID + "/input/0?offset=0"
	for _, tc := range []struct {
		name, method, route, bearer, extra string
		waitForShortToExpire               bool
		status                             int
	}{
		{"short JSON", "POST", uploadJobsRoute, f.clients["second"].bearer, "Content-Type: application/json\r\n", true, 400},
		{"whole public", "POST", fixturePublicUploadRoute(hash, "/idle.bin"), "", "", false, 408},
		{"public chunk", "POST", fixturePublicUploadRoute(hash, "/idle-chunk.bin"), "",
			"X-File-Upload-Session: synthetic-idle\r\nX-File-Chunk-Offset: 0\r\nX-File-Total-Size: 4\r\n", false, 408},
		{"mobile chunk", "PUT", mobile, f.clients["second"].bearer, "", false, 408},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, finished := deadlineTestServer(t, f.app, true)
			conn, err := deadlineTestDial(t.Context(), "tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			var auth string
			if tc.bearer != "" {
				auth = "Authorization: Bearer " + tc.bearer + "\r\n"
			}
			if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: finder.test\r\nContent-Length: 4\r\n%s%s\r\na",
				tc.method, tc.route, auth, tc.extra); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: tc.method})
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != tc.status {
				t.Fatalf("HTTP %d, want %d", response.StatusCode, tc.status)
			}
			elapsed := awaitDeadlineHandler(t, finished)
			if tc.waitForShortToExpire {
				if elapsed >= 450*time.Millisecond {
					t.Fatalf("short request received transfer deadline: %v", elapsed)
				}
			} else if elapsed < 400*time.Millisecond || !response.Close {
				t.Fatalf("upload idle limit not applied: elapsed=%v closed=%t", elapsed, response.Close)
			}
		})
	}
	assertPublicUploadAbsent(t, f, "first/idle.bin")
	assertPublicUploadAbsent(t, f, "first/idle-chunk.bin")
	assertPublicUploadAbsent(t, f, "second/idle.bin")
	manifest := f.request("second", http.MethodGet, uploadJobsRoute+"/"+job.ID+"/input", nil, http.StatusOK)
	inputs := previewTestJSON[[]workspaceJobInputRow](t, manifest)
	if len(inputs) != 1 || inputs[0].Offset != 0 {
		t.Fatal("stalled mobile chunk advanced the receipt")
	}
	if entries, err := os.ReadDir(f.stage); err != nil || len(entries) != 0 {
		t.Fatalf("stalled upload left staging data: count=%d error=%v", len(entries), err)
	}

	t.Run("download abandoned after response headers", func(t *testing.T) {
		const size = 4 << 20
		if err := os.WriteFile(filepath.Join(f.files, "second/idle-download.bin"), make([]byte, size), 0600); err != nil {
			t.Fatal(err)
		}
		server, finished := deadlineTestServer(t, f.app, true)
		conn, err := deadlineTestDial(t.Context(), "tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
		if _, err := fmt.Fprintf(conn, "GET /api/resources/download?source=Demo&file=/idle-download.bin HTTP/1.1\r\n"+
			"Host: finder.test\r\nAuthorization: Bearer %s\r\n\r\n", f.clients["second"].bearer); err != nil {
			t.Fatal(err)
		}
		response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("HTTP %d", response.StatusCode)
		}
		if elapsed := awaitDeadlineHandler(t, finished); elapsed < 400*time.Millisecond || elapsed > 1500*time.Millisecond {
			t.Fatalf("abandoned download left at %v, want the idle deadline", elapsed)
		}
		if n, err := io.Copy(io.Discard, response.Body); n == size || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected a truncated download, bytes=%d error=%v", n, err)
		}
	})
}

func TestHTTP2UploadTimeoutLeavesConnectionAvailable(t *testing.T) {
	f := newUploadFixture(t)
	hash := fixtureUploadShare(t, f, 4).Hash
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.app.ServeHTTP(deadlineTestWriter{ResponseWriter: w}, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 3 * time.Second

	reader, writer := io.Pipe()
	defer writer.Close()
	req := deadlineTestRequest(t, server, http.MethodPost, fixturePublicUploadRoute(hash, "/idle-h2.bin"), reader)
	req.ContentLength = 4
	var uploadConn net.Conn
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { uploadConn = info.Conn },
	}))
	res, err := client.Do(req)
	if err != nil {
		t.Fatal("stalled HTTP/2 upload did not return a response")
	}
	_ = res.Body.Close()
	if res.ProtoMajor != 2 || res.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("stalled upload returned %s HTTP %d", res.Proto, res.StatusCode)
	}
	assertPublicUploadAbsent(t, f, "first/idle-h2.bin")

	var healthConn net.Conn
	req = deadlineTestRequest(t, server, http.MethodGet, "/health", nil)
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { healthConn = info.Conn },
	}))
	res, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || uploadConn == nil || uploadConn != healthConn {
		t.Fatal("unrelated request could not reuse the HTTP/2 connection")
	}
}

type deadlinePacedBody struct {
	data     *bytes.Reader
	started  time.Time
	duration time.Duration
}

func (r *deadlinePacedBody) Read(p []byte) (int, error) {
	if r.started.IsZero() {
		r.started = time.Now()
	}
	sent := r.data.Size() - int64(r.data.Len())
	if r.data.Len() > 0 {
		time.Sleep(time.Until(r.started.Add(r.duration * time.Duration(sent) / time.Duration(r.data.Size()))))
	}
	return r.data.Read(p)
}

func (r *deadlinePacedBody) Close() error { return nil }

func deadlineTestClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{DialContext: deadlineTestDial, DisableKeepAlives: true, DisableCompression: true}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 90 * time.Second}
}

func assertPacedHandler(t *testing.T, finished <-chan time.Duration, minimum time.Duration) {
	t.Helper()
	elapsed := awaitDeadlineHandler(t, finished)
	t.Logf("server transfer completed in %v", elapsed.Round(time.Millisecond))
	if elapsed <= minimum {
		t.Fatalf("server completed in %v, want more than %v", elapsed, minimum)
	}
}

func TestHTTPSlowTransfers(t *testing.T) {
	if os.Getenv("FINDER_TEST_SLOW_HTTP") != "1" {
		t.Skip("set FINDER_TEST_SLOW_HTTP=1 to exercise real transfers beyond 35 seconds")
	}
	testPacedTransfers(t, false, 48*time.Second, 40*time.Second, 35*time.Second,
		[]string{"download", "media range", "public download", "MCP download"},
		[]string{"whole public", "public chunk", "mobile chunk"})
}

func TestHTTPProgressRenewsDeadline(t *testing.T) {
	testPacedTransfers(t, true, 3*time.Second, 3*time.Second, 2*time.Second,
		[]string{"public download", "web asset"}, []string{"whole public", "mobile chunk"})
}

func testPacedTransfers(t *testing.T, accelerate bool, downloadTime, uploadTime, minimum time.Duration,
	downloads, uploads []string,
) {
	t.Helper()
	payload := bytes.Repeat([]byte("0123456789abcdef"), upload.ChunkSize/16)
	for _, mode := range downloads {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var handler http.Handler
			var route, bearer string
			var checkDownloadCount func()
			status := http.StatusOK
			expected := payload
			switch mode {
			case "web asset":
				a, dist := newTestWebApp(t, "/finder/", "", time.Now)
				writeWebFixture(t, filepath.Join(dist, testEntryAsset), payload)
				handler, route = a, "/finder/public/static/"+testEntryAsset
			case "MCP download":
				f := newMCPFileFixture(t)
				f.put("shared/slow.bin", string(payload))
				grant := f.grant("241", "slow-download", "finder:read finder:download")
				signed := f.call(grant, "get_download_url", map[string]any{
					"source": "Demo", "path": "/slow.bin", "request_id": mcpFileTestRequestID(531),
				}, http.StatusOK, "")["url"].(string)
				link, err := url.Parse(signed)
				if err != nil {
					t.Fatal("fixture did not issue a parseable link")
				}
				handler, route = f.app, link.RequestURI()
			default:
				f := newPreviewFixture(t)
				if err := os.WriteFile(filepath.Join(f.root, "shared/slow.mp4"), payload, 0600); err != nil {
					t.Fatal(err)
				}
				handler = f.app
				if mode == "public download" {
					f.exec(t, `INSERT INTO shares(hash,user_id,source,path) VALUES ('slow-share','1','Demo','/shared')`)
					route = "/finder/public/api/resources/download?hash=slow-share&file=%2Fslow.mp4"
					checkDownloadCount = func() {
						if got := f.downloadCount(t, "slow-share"); got != 1 {
							t.Fatalf("public download count = %d, want 1", got)
						}
					}
				} else {
					actor := f.session(t, "1")
					query := url.Values{"source": {"Demo"}, "file": {"/shared/slow.mp4"}}
					bearer, route = actor.Raw, "/finder/api/resources/download"
					if mode == "media range" {
						query.Set("viewToken", f.issue(t, actor))
						route, status = "/finder/api/media/stream", http.StatusPartialContent
						expected = payload[1 : len(payload)-1]
					}
					route += "?" + query.Encode()
				}
			}
			server, finished := deadlineTestServer(t, handler, accelerate)
			req := deadlineTestRequest(t, server, http.MethodGet, route, nil)
			if bearer != "" {
				req.Header.Set("Authorization", "Bearer "+bearer)
			}
			if status == http.StatusPartialContent {
				req.Header.Set("Range", fmt.Sprintf("bytes=1-%d", len(payload)-2))
			}
			response, err := deadlineTestClient(t).Do(req)
			if err != nil {
				t.Fatal("download failed before receiving headers")
			}
			defer response.Body.Close()
			if response.StatusCode != status || response.ContentLength != int64(len(expected)) {
				t.Fatalf("download returned HTTP %d and length %d", response.StatusCode, response.ContentLength)
			}
			if status == http.StatusPartialContent {
				if expectedRange := fmt.Sprintf("bytes 1-%d/%d", len(payload)-2, len(payload)); response.Header.Get("Content-Range") != expectedRange {
					t.Fatal("incorrect Content-Range")
				}
			}
			start := time.Now()
			block := make([]byte, 128<<10)
			for offset := 0; offset < len(expected); {
				time.Sleep(time.Until(start.Add(downloadTime * time.Duration(offset) / time.Duration(len(expected)))))
				n := min(len(block), len(expected)-offset)
				if _, err := io.ReadFull(response.Body, block[:n]); err != nil || !bytes.Equal(block[:n], expected[offset:offset+n]) {
					t.Fatalf("download mismatch at byte %d: %v", offset, err)
				}
				offset += n
			}
			assertPacedHandler(t, finished, minimum)
			if checkDownloadCount != nil {
				checkDownloadCount()
			}
		})
	}
	for _, mode := range uploads {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newUploadFixture(t)
			server, finished := deadlineTestServer(t, f.app, accelerate)
			paced := &deadlinePacedBody{data: bytes.NewReader(payload), duration: uploadTime}
			var req *http.Request
			var published string
			var jobID string
			if mode == "mobile chunk" {
				job := f.submit("second", jobs.Request{Kind: "upload",
					Items: []jobs.Item{uploadTestFile("/slow.bin", int64(len(payload)))}})
				jobID, published = job.ID, "second/slow.bin"
				req = deadlineTestRequest(t, server, http.MethodPut, uploadJobsRoute+"/"+jobID+"/input/0?offset=0", paced)
				req.Header.Set("Authorization", "Bearer "+f.clients["second"].bearer)
			} else {
				hash := fixtureUploadShare(t, f, int64(len(payload))).Hash
				published = "first/slow.bin"
				req = deadlineTestRequest(t, server, http.MethodPost, fixturePublicUploadRoute(hash, "/slow.bin"), paced)
				if mode == "public chunk" {
					req.Header.Set("X-File-Upload-Session", "slow-fixture")
					req.Header.Set("X-File-Chunk-Offset", "0")
					req.Header.Set("X-File-Total-Size", strconv.Itoa(len(payload)))
				}
			}
			req.ContentLength = int64(len(payload))
			response, err := deadlineTestClient(t).Do(req)
			if err != nil {
				t.Fatal("upload failed before receiving a response")
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("upload returned HTTP %d", response.StatusCode)
			}
			if _, err := io.Copy(io.Discard, response.Body); err != nil {
				t.Fatal(err)
			}
			assertPacedHandler(t, finished, minimum)
			if jobID != "" {
				f.done("second", jobID, "completed")
			}
			f.assertFile(published, payload)
		})
	}
}
