package server

import (
	"encoding/json"
	"net/http"

	"go.majorcontext.com/ward/wardapi"
)

type code = wardapi.Code

const (
	codeUnauthorized     = wardapi.CodeUnauthorized
	codeForbidden        = wardapi.CodeForbidden
	codeNotFound         = wardapi.CodeNotFound
	codeInvalidBody      = wardapi.CodeInvalidBody
	codeMethodNotAllowed = wardapi.CodeMethodNotAllowed
	codeInternal         = wardapi.CodeInternal
	codeLandConflict     = wardapi.CodeLandConflict
	codeLandInvalid      = wardapi.CodeLandInvalid
	codeRefNotAllowed    = wardapi.CodeRefNotAllowed
	codeLandIDInUse      = wardapi.CodeLandIDInUse
	codeTooManyLands     = wardapi.CodeTooManyLands
	codeLandTimeout      = wardapi.CodeLandTimeout
	codeLeaseLost        = wardapi.CodeLeaseLost
	codeKeyExists        = wardapi.CodeKeyExists
)

var statuses = map[code]int{
	codeUnauthorized:     http.StatusUnauthorized,
	codeForbidden:        http.StatusForbidden,
	codeNotFound:         http.StatusNotFound,
	codeInvalidBody:      http.StatusBadRequest,
	codeMethodNotAllowed: http.StatusMethodNotAllowed,
	codeInternal:         http.StatusInternalServerError,
	codeLandConflict:     http.StatusConflict,
	codeLandInvalid:      http.StatusBadRequest,
	codeRefNotAllowed:    http.StatusForbidden,
	codeLandIDInUse:      http.StatusConflict,
	codeTooManyLands:     http.StatusTooManyRequests,
	codeLandTimeout:      http.StatusGatewayTimeout,
	codeLeaseLost:        http.StatusGone,
	codeKeyExists:        http.StatusConflict,

	wardapi.CodeTooManyRequests: http.StatusTooManyRequests,

	wardapi.CodeHomeElsewhere:    http.StatusConflict,
	wardapi.CodeHomeUnknown:      http.StatusServiceUnavailable,
	wardapi.CodeHomeUnavailable:  http.StatusServiceUnavailable,
	wardapi.CodeRevokeNotInForce: http.StatusServiceUnavailable,
	wardapi.CodeHomeRefused:      http.StatusForbidden,
}

// writeError is the only writer of an error body.
func writeError(w http.ResponseWriter, c code, message string) { writeErrorDetails(w, c, message, nil) }

func writeErrorDetails(w http.ResponseWriter, c code, message string, details map[string]any) {
	writeJSON(w, statuses[c], wardapi.ErrorBody{Error: wardapi.Error{Code: c, Message: message, Details: details}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
