package api

import (
	"encoding/json"
	"net/http"

	"github.com/tamas-labs/vela/internal/api/gen"
)

// writeError answers with an error in the format of the spec:
// {"error": {"code": "...", "message": "..."}}.
func writeError(w http.ResponseWriter, status int, code gen.ErrorCode, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status is sent; a failed write means the client is gone.
	_ = json.NewEncoder(w).Encode(gen.Error{Error: gen.ErrorBody{Code: code, Message: message}})
}
