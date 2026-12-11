package dashboard

import (
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"slices"
)

// writeJSON sends a JSON response with the given status code. Sets
// Cache-Control: no-store on every JSON response: all dashboard JSON
// payloads are dynamic and must not be cached by intermediaries.
// r carries the request id onto the encode-failure log line, which every
// other log line on the request path already carries.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("Failed to encode JSON response", "error", err, "status", status, "path", r.URL.Path, "request_id", requestIDFromContext(r.Context()))
	}
}

// jsonError sends a JSON error response: {"error": "..."}.
func jsonError(w http.ResponseWriter, r *http.Request, msg string, status int) {
	writeJSON(w, r, status, map[string]string{"error": msg})
}

// parseFormPOST validates the request Content-Type and parses the form body
// (capped at maxBodySize). On failure it writes the appropriate JSON error
// response and returns false. logCtx is included in WARN logs to identify
// the calling endpoint.
func parseFormPOST(w http.ResponseWriter, r *http.Request, logCtx string) bool {
	reqID := requestIDFromContext(r.Context())
	if r.ContentLength != 0 {
		ct := r.Header.Get("Content-Type")
		if ct == "" {
			slog.Warn(logCtx+": missing content type", "request_id", reqID)
			jsonError(w, r, "Content-Type must be application/x-www-form-urlencoded", http.StatusUnsupportedMediaType)
			return false
		}
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/x-www-form-urlencoded" {
			slog.Warn(logCtx+": unsupported content type", "content_type", ct, "request_id", reqID)
			jsonError(w, r, "Content-Type must be application/x-www-form-urlencoded", http.StatusUnsupportedMediaType)
			return false
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	if err := r.ParseForm(); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			slog.Warn(logCtx+": request body too large", "request_id", reqID)
			jsonError(w, r, "Request body too large", http.StatusRequestEntityTooLarge)
		} else {
			slog.Warn(logCtx+": failed to parse form body", "error", err, "request_id", reqID)
			jsonError(w, r, "Invalid request body", http.StatusBadRequest)
		}
		return false
	}
	stripFormBOM(r)
	return true
}

// stripFormBOM applies stripBOM to every parsed form value. Percent-decoding
// already happened, so a BOM here is a decoded U+FEFF at a value head.
func stripFormBOM(r *http.Request) {
	for key, vals := range r.PostForm {
		for i, v := range vals {
			vals[i] = stripBOM(v)
		}
		r.PostForm[key] = vals
	}
	for key, vals := range r.Form {
		if _, inBody := r.PostForm[key]; inBody {
			continue
		}
		for i, v := range vals {
			vals[i] = stripBOM(v)
		}
		r.Form[key] = vals
	}
}

func formFieldSet(keys ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		set[key] = struct{}{}
	}
	return set
}

// rejectUnknownPostFormFields applies the allowlist to the request body
// only. A repeated field is rejected too: FormValue returns the first
// value, so a client that sends dest_node twice would otherwise be answered
// as if the second value had never been sent. Same contract as
// rejectQueryParams on the GET endpoints.
func rejectUnknownPostFormFields(w http.ResponseWriter, r *http.Request, allowed map[string]struct{}, logCtx string) bool {
	return checkFields(w, r, r.PostForm, allowed, logCtx)
}

// rejectUnknownFormFields applies the allowlist to r.Form, the merge of the
// request body and the query string. Endpoints documented to accept a
// parameter in either place need this rather than rejectUnknownPostFormFields,
// so a misspelled name is rejected whichever transport carried it. It also
// rejects a field given more than once across the merge: FormValue returns
// the first value, so a target supplied in both the query string and the
// body (or twice in one) would otherwise silently shadow the second value,
// unlike GET /api/status cursors.
func rejectUnknownFormFields(w http.ResponseWriter, r *http.Request, allowed map[string]struct{}, logCtx string) bool {
	return checkFields(w, r, r.Form, allowed, logCtx)
}

// rejectQueryParams applies the allowlist to the query string and rejects a
// parameter given more than once. Query().Get returns the first value, so a
// repeated or misspelled cursor would otherwise be answered as if the client
// had sent the value the handler happened to read.
func rejectQueryParams(w http.ResponseWriter, r *http.Request, allowed map[string]struct{}, logCtx string) bool {
	return checkFields(w, r, r.URL.Query(), allowed, logCtx)
}

func checkFields(w http.ResponseWriter, r *http.Request, fields map[string][]string, allowed map[string]struct{}, logCtx string) bool {
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if _, ok := allowed[key]; !ok {
			slog.Warn(logCtx+": unknown form field", "field", key, "request_id", requestIDFromContext(r.Context()))
			jsonError(w, r, "Unknown form field: "+key, http.StatusBadRequest)
			return false
		}
		if len(fields[key]) > 1 {
			slog.Warn(logCtx+": repeated form field", "field", key, "request_id", requestIDFromContext(r.Context()))
			jsonError(w, r, "Repeated form field: "+key, http.StatusBadRequest)
			return false
		}
	}
	return true
}
