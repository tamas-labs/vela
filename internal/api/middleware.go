package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"log/slog"
	"mime"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/tamas-labs/vela/internal/api/gen"
)

// The body limits: a JSON body is small, a multipart one carries a .torrent
// file.
const (
	maxJSONBody      = 64 << 10
	maxMultipartBody = 10 << 20
)

// maxRequestIDLen bounds an X-Request-ID taken from the client.
const maxRequestIDLen = 64

// requestIDKey is the context key of the request ID.
type requestIDKey struct{}

// requestID returns the ID of the request ctx belongs to, or "" outside one.
func requestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// withRequestID gives every request an ID: the X-Request-ID it came with, if
// that is short and harmless in a log line, a new one otherwise. The ID goes
// back in the X-Request-ID header of the response and in every log line of
// the request.
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !validRequestID(id) {
			id = rand.Text()
		}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

// validRequestID accepts 1 to maxRequestIDLen letters, digits, '-', '_' and '.'.
func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLen {
		return false
	}
	for _, c := range []byte(id) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

// statusWriter records the status and the size of a response.
type statusWriter struct {
	http.ResponseWriter
	status int
	size   int64
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.size += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the writer underneath.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// logAccess writes a line per request: method, path, status, duration and
// response size, never a header, so never the API key, nor the query. The
// mobile app polls the list every second, so a success is logged at debug
// level, a client error at info and a server error at warn.
func (s *Server) logAccess(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		level := slog.LevelDebug
		switch {
		case status >= 500:
			level = slog.LevelWarn
		case status >= 400:
			level = slog.LevelInfo
		}
		s.logger.LogAttrs(r.Context(), level, "request",
			slog.String("request_id", requestID(r.Context())),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", status),
			slog.Duration("duration", time.Since(start)),
			slog.Int64("size", sw.size))
	})
}

// recoverPanic turns a panic of a handler into a 500 with a JSON error, and
// logs it with the stack. The daemon goes on. http.ErrAbortHandler is passed
// on: it is how a handler aborts on purpose.
func (s *Server) recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler {
				panic(v)
			}
			s.logger.LogAttrs(r.Context(), slog.LevelError, "panic",
				slog.String("request_id", requestID(r.Context())),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Any("panic", v),
				slog.String("stack", string(debug.Stack())))
			if sw.status != 0 {
				// The response has begun: cut it, so the client sees it is broken.
				panic(http.ErrAbortHandler)
			}
			writeError(sw, internalError.status, internalError.code, internalError.message)
		}()
		next.ServeHTTP(sw, r)
	})
}

// healthPath is the one route that needs no API key.
const healthPath = "/api/v1/health"

// requireAPIKey answers a request with a 401 unless its X-API-Key header
// holds the API key; GET and HEAD of healthPath pass without it. It sits in
// front of the routing, so without the key an unknown route or method is a
// 401 too, not a 404 or 405, and the routes cannot be probed. The 401 has no
// WWW-Authenticate header: the key is not an HTTP authentication scheme.
//
// The keys are compared through their SHA-256 sums in constant time, so the
// time of the comparison tells neither the key nor its length. An empty API
// key lets no request through.
func (s *Server) requireAPIKey(next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(s.apiKey))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == healthPath && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			next.ServeHTTP(w, r)
			return
		}
		got := sha256.Sum256([]byte(r.Header.Get("X-API-Key")))
		if s.apiKey == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			writeError(w, http.StatusUnauthorized, gen.ErrorCodeUnauthorized, "missing or wrong API key")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// limitBody bounds the request body: maxMultipartBody for a multipart one,
// maxJSONBody for anything else. A body known to be too large is answered with
// 413 at once; one that turns out too large fails the read, which the
// handlers answer with 413 too.
func (s *Server) limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(maxJSONBody)
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && mt == "multipart/form-data" {
			limit = maxMultipartBody
		}
		if r.ContentLength > limit {
			s.writeErr(w, r, &http.MaxBytesError{Limit: limit})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}

// jsonFallback answers the requests that match no route of mux with a JSON
// error instead of the plain text of http.ServeMux: 404 for an unknown path,
// 405 for a known path with another method, with the Allow header mux sets.
// Its redirects to a cleaned path are passed on as they are.
func jsonFallback(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(&fallbackWriter{ResponseWriter: w}, r)
	})
}

// fallbackWriter replaces a 404 or 405 of http.ServeMux with a JSON error and
// drops the plain text body that follows.
type fallbackWriter struct {
	http.ResponseWriter
	replaced bool
}

func (w *fallbackWriter) WriteHeader(status int) {
	switch status {
	case http.StatusNotFound:
		w.replaced = true
		writeError(w.ResponseWriter, status, gen.ErrorCodeNotFound, "no such route")
	case http.StatusMethodNotAllowed:
		w.replaced = true
		writeError(w.ResponseWriter, status, gen.ErrorCodeMethodNotAllowed, "method not allowed; see the Allow header")
	default:
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *fallbackWriter) Write(b []byte) (int, error) {
	if w.replaced {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}
