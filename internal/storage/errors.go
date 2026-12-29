package storage

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Error is a failure the client may see. Status is the real status (used as
// is by S3 and TUS); the REST API answers 400 for anything but 500 unless
// REST is set, and carries the real one in the body.
type Error struct {
	Code, Name, Message, Resource string
	Status, REST                  int
	Size                          int64 // object size, for 416
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func (e *Error) restStatus() int {
	switch {
	case e.REST != 0:
		return e.REST
	case e.Status == 500:
		return 500
	}
	return 400
}

func newErr(status int, code, name, msg string) *Error {
	if name == "" {
		name = code
	}
	return &Error{Code: code, Name: name, Message: msg, Status: status}
}

func (e *Error) at(resource string) *Error { e.Resource = resource; return e }

func isCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

func errNoSuchBucket(b string) *Error {
	return newErr(404, "NoSuchBucket", "Bucket not found", "Bucket not found").at(b)
}
func errNoSuchKey(k string) *Error {
	return newErr(404, "NoSuchKey", "not_found", "Object not found").at(k)
}
func errNoSuchUpload(id string) *Error {
	return newErr(404, "NoSuchUpload", "", "Upload not found").at(id)
}
func errAccessDenied(msg string) *Error {
	return newErr(403, "AccessDenied", "Unauthorized", msg)
}
func errKeyExists(k string) *Error {
	return newErr(409, "KeyAlreadyExists", "Duplicate", "The resource already exists").at(k)
}
func errTooLarge(what string) *Error {
	return newErr(413, "EntityTooLarge", "Payload too large", "The "+what+" exceeded the maximum allowed size")
}
func errInvalidRequest(msg string) *Error { return newErr(400, "InvalidRequest", "", msg) }
func errInvalidParam(p, msg string) *Error {
	if msg == "" {
		msg = "Invalid Parameter " + p
	}
	return newErr(400, "InvalidParameter", "", msg)
}
func errMissingParam(p string) *Error {
	return newErr(400, "MissingParameter", "", "Missing Required Parameter "+p)
}
func errInvalidKey(k string) *Error {
	return newErr(400, "InvalidKey", "", "Invalid key: "+k).at(k)
}
func errInvalidMime(m string) *Error {
	return newErr(415, "InvalidMimeType", "invalid_mime_type", "mime type "+m+" is not supported")
}
func errBucketName(b string) *Error {
	return newErr(400, "InvalidBucketName", "Invalid Input", "Bucket name invalid").at(b)
}
func errInvalidSignature(msg string) *Error {
	if msg == "" {
		msg = "Invalid signature"
	}
	return newErr(400, "InvalidSignature", "", msg)
}
func errExpired() *Error {
	return newErr(400, "ExpiredToken", "", "The provided token has expired.")
}
func errFeature(resource, feature string) *Error {
	return newErr(409, "FeatureNotEnabled", "", "The feature "+feature+" is not enabled for this resource").at(resource)
}
func errNotSupported(feature string) *Error {
	return newErr(409, "NotSupported", "", "The feature "+feature+" is not enabled for this resource")
}
func errNoContent(msg string) *Error {
	if msg == "" {
		msg = "No content provided"
	}
	return errInvalidRequest(msg)
}
func errLocked() *Error { return newErr(423, "ResourceLocked", "", "The resource is locked") }
func errInternal(msg string) *Error {
	return newErr(500, "InternalError", "", msg)
}
func errPrecondition() *Error {
	return newErr(412, "PreconditionFailed", "PreconditionFailed",
		"At least one of the pre-conditions you specified did not hold")
}
func errRenderPrecondition() *Error {
	e := newErr(412, "PreconditionFailed", "", "PreconditionFailed")
	e.REST = 412
	return e
}
func errRange(size int64) *Error {
	e := newErr(416, "InvalidRange", "invalid_range", "invalid range provided")
	e.REST, e.Size = 416, size
	return e
}
func errImage(status int, msg string) *Error {
	if status > 499 {
		return newErr(status, "InternalError", "", msg)
	}
	return newErr(status, "InvalidRequest", "", msg)
}

// mapPG turns a database error into the error the original reports for it.
func mapPG(err error) error {
	var known *Error
	if err == nil || errors.As(err, &known) {
		return err
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return err
	}
	switch pg.Code {
	case "42501":
		if strings.Contains(pg.Message, "row-level security") {
			return errAccessDenied("new row violates row-level security policy")
		}
		return errAccessDenied(pg.Message)
	case "23505":
		return newErr(409, "ResourceAlreadyExists", "Duplicate", "The resource already exists")
	case "23503":
		return newErr(404, "InvalidRequest", "", "The related resource does not exist")
	case "55P03", "40P01":
		return errLocked()
	case "57014", "25P03":
		e := newErr(544, "DatabaseTimeout", "", "The connection to the database timed out")
		e.REST = 544
		return e
	case "25006":
		return newErr(503, "DatabaseReadOnly", "", "The database is currently in read-only mode. Please try again later.")
	case "22P02", "22007", "22008":
		return errInvalidParam("", pg.Message)
	case "53300", "53400":
		e := newErr(429, "SlowDown", "too_many_connections", "Too many connections issued to the database")
		e.REST = 429
		return e
	case "42703", "42P01":
		msg := "The database schema is out of sync. Please run migrations or contact support."
		if pg.Where != "" {
			msg = "There is a database schema mismatch in a trigger or RLS policy: " + pg.Where
		}
		return newErr(503, "DatabaseSchemaMismatch", "", msg)
	}
	return newErr(500, "DatabaseError", "", "database error, code: "+pg.Code)
}

// asError hides the details of anything that was not meant for the client.
func asError(err error) *Error {
	var e *Error
	if errors.As(mapPG(err), &e) {
		return e
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return errTooLarge("object")
	}
	return newErr(500, "InternalError", "Internal", "Internal Server Error")
}

// staged headers describe the object, not the error that replaces it.
var stagedHeaders = []string{"Content-Type", "Content-Encoding", "Sb-Content-Encoding", "Content-Language",
	"Content-Range", "Content-Disposition", "Etag", "Last-Modified", "Expires", "Cache-Control", "Accept-Ranges",
	"X-Transformations", "X-Robots-Tag", "Content-Length"}

func clearStaged(h http.Header) {
	cached := h.Get("Cache-Control") != ""
	for _, k := range stagedHeaders {
		h.Del(k)
	}
	for k := range h {
		if strings.HasPrefix(k, "X-Amz-Meta-") {
			delete(h, k)
		}
	}
	if cached {
		h.Set("Cache-Control", "no-store")
	}
}

type errBody struct {
	StatusCode string `json:"statusCode"`
	Error      string `json:"error"`
	Message    string `json:"message"`
	Code       string `json:"code,omitempty"`
}

func writeErr(w http.ResponseWriter, err error) {
	e := asError(err)
	clearStaged(w.Header())
	st := e.restStatus()
	writeJSON(w, st, errBody{strconv.Itoa(e.Status), e.Name, e.Message, e.Code})
}
