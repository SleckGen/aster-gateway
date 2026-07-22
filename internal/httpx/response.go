package httpx

import (
	"encoding/json"
	"net/http"

	"aster-gateway/internal/apierror"
)

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// WriteJSON writes a JSON response with a stable content type.
func WriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// WriteError serializes only the public portion of an error.
func WriteError(w http.ResponseWriter, err error) {
	status, code, message := apierror.Public(err)
	WriteJSON(w, status, errorEnvelope{Error: errorBody{Code: code, Message: message}})
}
