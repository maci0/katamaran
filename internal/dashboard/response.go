package dashboard

import (
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strings"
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
	cleanFormValues(r)
	return true
}

// trimFormKeys are the form fields carrying a single identity token (node
// or pod names, IPs, loadgen target). The dashboard UI validates
// value.trim() but submits the raw field, so a pasted value padded with
// ASCII or Unicode spaces (NBSP included, which Go TrimSpace strips like
// JS trim) passed the client and then failed the server gate. Trimming
// these fields at ingestion makes the two agree; interior whitespace is
// untouched and still rejected by the existing validators.
var trimFormKeys = formFieldSet(
	"source_node", "dest_node",
	"source_pod_name", "source_pod_namespace",
	"dest_pod_name", "dest_pod_namespace",
	"dest_ip", "vm_ip", "target",
	"qmp_source", "qmp_dest", "tap", "tap_netns",
	"image", "downtime", "tunnel_mode",
	"shared_storage", "replay_cmdline", "auto_downtime",
)

// cleanFormValues applies stripBOM to every parsed form value and
// TrimSpace to the identity fields in trimFormKeys. Percent-decoding
// already happened, so a BOM here is a decoded U+FEFF at a value head.
// Order is load-bearing: stripBOM, TrimSpace, stripBOM, TrimSpace. A
// value pasted as BOM+tab+value ("\ufeff\tkube-system") or tab+BOM+value
// ("\ufeffkube-system" after a leading tab) hides the BOM behind
// whitespace Go's TrimSpace does it not fold (U+FEFF is not a Go space,
// though JS trim folds it), so BOM-first-only left "\tkube-system" or
// "\ufeffkube-system" for the validator to reject while the browser,
// which trims both, showed a clean value. Trimming first exposes the
// BOM; stripping it then re-trims any whitespace it sheltered. The
// second strip also covers BOM+whitespace+BOM+value. Interior BOMs
// stay untouched and still fail validation.
//
// ParseForm copies body values into r.Form under fresh backing arrays
// (its newValues helper), so cleaning r.PostForm alone leaves r.Form
// — the map FormValue reads — holding the raw padded values. Both maps
// are cleaned entry by entry; for a key present in both transports the
// r.Form slice is body values followed by query values, and every entry
// needs the same cleaning.
func cleanFormValues(r *http.Request) {
	clean := func(key, v string) string {
		if _, ok := trimFormKeys[key]; ok {
			v = strings.TrimSpace(stripBOM(strings.TrimSpace(stripBOM(v))))
			return v
		}
		return stripBOM(v)
	}
	for key, vals := range r.PostForm {
		for i, v := range vals {
			vals[i] = clean(key, v)
		}
		r.PostForm[key] = vals
	}
	for key, vals := range r.Form {
		for i, v := range vals {
			vals[i] = clean(key, v)
		}
		r.Form[key] = vals
	}
}

func formFieldSet(keys ...string) map[string]struct{} {
	if len(keys) == 0 {
		return emptyFormFieldSet
	}
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		set[key] = struct{}{}
	}
	return set
}

// emptyFormFieldSet is the shared allowlist for endpoints accepting no
// fields at all. checkFields only reads it, so one allocation serves
// every such request instead of a fresh empty map per call.
var emptyFormFieldSet = map[string]struct{}{}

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
