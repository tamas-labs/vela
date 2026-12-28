package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/watch"
)

// writeJSON answers with v as JSON.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status is sent; a failed write means the client is gone.
	_ = json.NewEncoder(w).Encode(v)
}

// writeError answers with an error in the format of the spec:
// {"error": {"code": "...", "message": "..."}}.
func writeError(w http.ResponseWriter, status int, code gen.ErrorCode, message string) {
	writeJSON(w, status, gen.Error{Error: gen.ErrorBody{Code: code, Message: message}})
}

// apiError is how an error is answered.
type apiError struct {
	status  int
	code    gen.ErrorCode
	message string
}

// internalError is the answer to an error the client can do nothing about;
// its details go only to the log.
var internalError = apiError{http.StatusInternalServerError, gen.ErrorCodeInternal, "internal error"}

// classify maps an error of the service, the engine or the request to its
// answer. This is the only place that does it. An error it does not know is
// an internal error.
func classify(err error) apiError {
	var tooLarge *http.MaxBytesError
	var setting *service.SettingError
	switch {
	case errors.As(err, &tooLarge):
		return apiError{http.StatusRequestEntityTooLarge, gen.ErrorCodeRequestTooLarge, err.Error()}
	case errors.As(err, &setting):
		// Named as the API names the field.
		return apiError{http.StatusBadRequest, gen.ErrorCodeInvalidInput, settingName(setting.Field) + ": " + setting.Err.Error()}
	case errors.Is(err, errNotImplemented):
		return apiError{http.StatusNotImplemented, gen.ErrorCodeNotImplemented, "not implemented yet"}
	case errors.Is(err, service.ErrInvalidPath):
		return apiError{http.StatusBadRequest, gen.ErrorCodeInvalidPath, err.Error()}
	case errors.Is(err, engine.ErrInvalidInput):
		return apiError{http.StatusBadRequest, gen.ErrorCodeInvalidInput, err.Error()}
	case errors.Is(err, engine.ErrNotFound), errors.Is(err, errFolderNotFound):
		return apiError{http.StatusNotFound, gen.ErrorCodeNotFound, err.Error()}
	case errors.Is(err, engine.ErrAlreadyExists):
		return apiError{http.StatusConflict, gen.ErrorCodeAlreadyExists, err.Error()}
	case errors.Is(err, service.ErrNotRestored):
		return apiError{http.StatusConflict, gen.ErrorCodeNotRestored, err.Error()}
	case errors.Is(err, service.ErrRemovePending):
		return apiError{http.StatusConflict, gen.ErrorCodeRemovePending, err.Error()}
	case errors.Is(err, engine.ErrMetadataPending):
		return apiError{http.StatusConflict, gen.ErrorCodeMetadataPending, err.Error()}
	case errors.Is(err, watch.ErrDisabled):
		return apiError{http.StatusConflict, gen.ErrorCodeWatchDisabled, err.Error()}
	case errors.Is(err, engine.ErrUnavailable):
		return apiError{http.StatusServiceUnavailable, gen.ErrorCodeEngineUnavailable, "the torrent client is not available now, try again later"}
	case errors.Is(err, service.ErrShuttingDown):
		return apiError{http.StatusServiceUnavailable, gen.ErrorCodeShuttingDown, "the daemon is shutting down"}
	default:
		return internalError
	}
}

// requestError answers a request whose parameters or body the generated code
// cannot bind: 413 if the body is too large, 400 otherwise.
func (s *Server) requestError(w http.ResponseWriter, r *http.Request, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		s.writeErr(w, r, err)
		return
	}
	writeError(w, http.StatusBadRequest, gen.ErrorCodeInvalidInput, err.Error())
}

// writeErr answers err as classify maps it. An internal error is logged with
// the request ID; the client gets no details.
func (s *Server) writeErr(w http.ResponseWriter, r *http.Request, err error) {
	e := classify(err)
	if e.status == http.StatusInternalServerError {
		s.logger.LogAttrs(r.Context(), slog.LevelError, "request failed",
			slog.String("request_id", requestID(r.Context())),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Any("error", err))
	}
	writeError(w, e.status, e.code, e.message)
}
