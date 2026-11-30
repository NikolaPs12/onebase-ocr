package odata

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

var (
	// ErrInvalidConfig indicates invalid client configuration.
	ErrInvalidConfig = errors.New("odata: invalid client configuration")
	// ErrEmptyEntity indicates that the entity name is empty.
	ErrEmptyEntity = errors.New("odata: entity name must not be empty")
	// ErrInvalidEntity indicates that the entity name contains forbidden path characters.
	ErrInvalidEntity = errors.New("odata: entity name contains invalid characters")
	// ErrEmptyGUID indicates that an empty or zero GUID was provided where a non-empty GUID is required.
	ErrEmptyGUID = errors.New("odata: GUID must not be empty or zero")
	// ErrInvalidGUID indicates that the GUID does not match the expected UUID format.
	ErrInvalidGUID = errors.New("odata: invalid GUID format")
	// ErrInvalidDestination indicates that dest is nil or not a pointer.
	ErrInvalidDestination = errors.New("odata: destination must be a non-nil pointer")
)

const maxRawBodyLen = 1024

// ODataError represents an error returned by the 1C:Enterprise OData service
// or an HTTP error response received from the server.
type ODataError struct {
	StatusCode int
	Code       string
	Message    string
	Lang       string
	RawBody    string
}

// Error implements the error interface.
func (e *ODataError) Error() string {
	statusText := http.StatusText(e.StatusCode)
	msg := e.Message
	if msg == "" {
		msg = statusText
	}

	if e.Code != "" {
		return fmt.Sprintf("odata error (status %d, code %s): %s", e.StatusCode, e.Code, msg)
	}
	return fmt.Sprintf("odata error (status %d): %s", e.StatusCode, msg)
}

// odataErrorEnvelope covers both 1C's "odata.error" and generic OData "error" wrappers.
type odataErrorEnvelope struct {
	ODataError *odataErrorPayload `json:"odata.error"`
	Error      *odataErrorPayload `json:"error"`
}

type odataErrorPayload struct {
	Code    string          `json:"code"`
	Message json.RawMessage `json:"message"`
}

type odataErrorMessageObj struct {
	Lang  string `json:"lang"`
	Value string `json:"value"`
}

func parseODataError(statusCode int, body []byte) *ODataError {
	raw := strings.TrimSpace(string(body))
	if len(raw) > maxRawBodyLen {
		raw = raw[:maxRawBodyLen] + "..."
	}

	odataErr := &ODataError{
		StatusCode: statusCode,
		RawBody:    raw,
	}

	if len(body) > 0 {
		var env odataErrorEnvelope
		if err := json.Unmarshal(body, &env); err == nil {
			payload := env.ODataError
			if payload == nil {
				payload = env.Error
			}
			if payload != nil {
				odataErr.Code = strings.TrimSpace(payload.Code)
				odataErr.Lang, odataErr.Message = extractErrorMessage(payload.Message)
				if odataErr.Message != "" || odataErr.Code != "" {
					return odataErr
				}
			}
		}
	}

	if raw != "" {
		odataErr.Message = raw
	} else {
		odataErr.Message = http.StatusText(statusCode)
	}
	return odataErr
}

func extractErrorMessage(raw json.RawMessage) (lang, value string) {
	if len(raw) == 0 {
		return "", ""
	}

	var obj odataErrorMessageObj
	if err := json.Unmarshal(raw, &obj); err == nil && (obj.Value != "" || obj.Lang != "") {
		return strings.TrimSpace(obj.Lang), strings.TrimSpace(obj.Value)
	}

	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return "", strings.TrimSpace(str)
	}

	return "", ""
}
