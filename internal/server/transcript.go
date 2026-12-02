package server

import (
	"bytes"
	"io"
	"net/http"
	"time"

	"github.com/resillm/resillm/internal/transcript"
)

// transcriptMiddleware captures the request and response of an LLM endpoint
// and hands them to the transcript writer after the handler returns. Parsing,
// stream assembly and disk I/O happen on the writer goroutine.
func (s *Server) transcriptMiddleware(endpoint string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.transcripts == nil {
			next(w, r)
			return
		}

		// Fix the request ID here so the transcript and the handler agree
		requestID := r.Header.Get("X-Request-ID")
		if requestID == "" {
			requestID = generateRequestID()
			r.Header.Set("X-Request-ID", requestID)
		}
		session := transcript.ResolveSession(r.Header.Get(transcript.SessionHeader), s.transcriptDefaultSession)

		reqBuf := &bytes.Buffer{}
		r.Body = &teeReadCloser{Reader: io.TeeReader(r.Body, reqBuf), Closer: r.Body}

		rec := &transcript.Record{}
		r = r.WithContext(transcript.NewContext(r.Context(), rec))

		cw := &captureWriter{ResponseWriter: w, statusCode: http.StatusOK}
		start := time.Now()
		next(cw, r)

		s.transcripts.Submit(transcript.Pending{
			Timestamp:           start,
			RequestID:           requestID,
			Session:             session,
			Endpoint:            endpoint,
			Status:              cw.statusCode,
			Latency:             time.Since(start),
			RequestBody:         reqBuf.Bytes(),
			ResponseBody:        cw.body.Bytes(),
			ResponseContentType: cw.Header().Get("Content-Type"),
			Record:              *rec,
		})
	}
}

type teeReadCloser struct {
	io.Reader
	io.Closer
}

// captureWriter records status and body while passing everything through
type captureWriter struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
	body        bytes.Buffer
}

func (cw *captureWriter) WriteHeader(code int) {
	if !cw.wroteHeader {
		cw.statusCode = code
		cw.wroteHeader = true
	}
	cw.ResponseWriter.WriteHeader(code)
}

func (cw *captureWriter) Write(b []byte) (int, error) {
	cw.wroteHeader = true
	cw.body.Write(b)
	return cw.ResponseWriter.Write(b)
}

// Flush implements http.Flusher for streaming
func (cw *captureWriter) Flush() {
	if f, ok := cw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer
func (cw *captureWriter) Unwrap() http.ResponseWriter {
	return cw.ResponseWriter
}
