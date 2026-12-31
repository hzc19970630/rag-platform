package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
)

const (
	accessContextKey = "access_context"
	errorCodeCtxKey  = "error_code"
)

func writeRateLimited(c *gin.Context, retryAfter time.Duration) {
	seconds := int(math.Ceil(retryAfter.Seconds()))
	if seconds <= 0 {
		seconds = 60
	}
	c.Header("Retry-After", strconv.Itoa(seconds))
	writeError(c, apperror.ErrRateLimited)
}

func accessContext(c *gin.Context) authz.AccessContext {
	value, exists := c.Get(accessContextKey)
	if !exists {
		return authz.AccessContext{}
	}
	return value.(authz.AccessContext)
}

type domainErrorSpec struct {
	status     int
	code       string
	message    string
	scimType   string
	scimDetail string
	matched    bool
}

// classifyDomainError is the single source of truth mapping domain, validation,
// and transport errors to HTTP status codes, machine error codes, and SCIM
// error descriptors across REST, Remote MCP, and SCIM endpoints.
func classifyDomainError(err error) domainErrorSpec {
	spec := domainErrorSpec{
		status:     http.StatusInternalServerError,
		code:       apperror.CodeInternal,
		scimDetail: "internal server error",
	}
	if err == nil {
		return spec
	}
	var syntaxError *json.SyntaxError
	var typeError *json.UnmarshalTypeError
	var maxBytesError *http.MaxBytesError
	var validation *apperror.ValidationError
	var fieldErrors validator.ValidationErrors
	fieldValidation := errors.As(err, &fieldErrors)
	invalidJSON := errors.As(err, &syntaxError) || errors.As(err, &typeError) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
	switch {
	case errors.As(err, &maxBytesError) || errors.Is(err, apperror.ErrPayloadTooLarge):
		// Both the JSON cap, multipart envelope cap, and file size cap surface
		// as HTTP 413 Payload Too Large with a stable machine error code.
		return domainErrorSpec{
			status:     http.StatusRequestEntityTooLarge,
			code:       apperror.CodePayloadTooLarge,
			scimType:   "tooMany",
			scimDetail: "request payload exceeds limit",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrUnauthenticated):
		return domainErrorSpec{
			status:     http.StatusUnauthorized,
			code:       apperror.CodeUnauthenticated,
			scimDetail: "authentication required",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrPasswordChangeRequired):
		return domainErrorSpec{
			status:     http.StatusForbidden,
			code:       apperror.CodePasswordChangeRequired,
			scimDetail: "forbidden",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrMFASetupRequired):
		return domainErrorSpec{
			status:     http.StatusForbidden,
			code:       apperror.CodeMFASetupRequired,
			scimDetail: "forbidden",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrForbidden):
		return domainErrorSpec{
			status:     http.StatusForbidden,
			code:       apperror.CodeForbidden,
			scimDetail: "forbidden",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrEgressDenied):
		return domainErrorSpec{
			status:     http.StatusForbidden,
			code:       apperror.CodeEgressDenied,
			scimDetail: "forbidden",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrDLPBlocked):
		return domainErrorSpec{
			status:     http.StatusUnprocessableEntity,
			code:       apperror.CodeDLPBlocked,
			scimDetail: "forbidden",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrNotFound):
		return domainErrorSpec{
			status:     http.StatusNotFound,
			code:       apperror.CodeNotFound,
			scimDetail: "resource not found",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrLegalHoldActive):
		return domainErrorSpec{
			status:     http.StatusConflict,
			code:       apperror.CodeLegalHoldActive,
			scimType:   "uniqueness",
			scimDetail: "resource conflict",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrConflict):
		return domainErrorSpec{
			status:     http.StatusConflict,
			code:       apperror.CodeConflict,
			scimType:   "uniqueness",
			scimDetail: "resource conflict",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrNotReady):
		// The resource is readable but its content is not available yet: the
		// client must show a processing/failed state, not partial content.
		return domainErrorSpec{
			status:     http.StatusConflict,
			code:       apperror.CodeNotReady,
			scimDetail: "resource conflict",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrRateLimited):
		return domainErrorSpec{
			status:     http.StatusTooManyRequests,
			code:       apperror.CodeRateLimited,
			scimDetail: "rate limit exceeded",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrQuotaExceeded):
		return domainErrorSpec{
			status:     http.StatusTooManyRequests,
			code:       apperror.CodeQuotaExceeded,
			scimDetail: "rate limit exceeded",
			matched:    true,
		}
	case errors.Is(err, apperror.ErrContentUnavailable):
		// The document exists but its stored payload is missing. Do not echo
		// the storage error: it carries the object key.
		return domainErrorSpec{
			status:     http.StatusConflict,
			code:       apperror.CodeContentUnavailable,
			message:    "document content is unavailable in object storage",
			scimDetail: "document content is unavailable in object storage",
			matched:    true,
		}
	case errors.Is(err, context.DeadlineExceeded):
		// The request deadline fired while a dependency was still working. A
		// gateway timeout tells the client to retry rather than treating it as
		// a server bug.
		return domainErrorSpec{
			status:     http.StatusGatewayTimeout,
			code:       apperror.CodeTimeout,
			scimDetail: "request timeout",
			matched:    true,
		}
	case errors.Is(err, context.Canceled):
		// The client closed the connection or explicitly cancelled the request.
		// Map cleanly to HTTP 499 (Client Closed Request) instead of 500
		// internal_error so client disconnects do not pollute server 5xx SLOs.
		return domainErrorSpec{
			status:     499,
			code:       "request_cancelled",
			message:    "request was cancelled",
			scimDetail: "request was cancelled",
			matched:    true,
		}
	case errors.As(err, &validation):
		return domainErrorSpec{
			status:     http.StatusBadRequest,
			code:       apperror.CodeInvalidRequest,
			scimType:   "invalidValue",
			scimDetail: validation.Error(),
			matched:    true,
		}
	case fieldValidation:
		// Binding errors carry validator struct/field paths; keep the response
		// stable instead of echoing implementation details.
		return domainErrorSpec{
			status:     http.StatusBadRequest,
			code:       apperror.CodeInvalidRequest,
			message:    "request validation failed",
			scimType:   "invalidValue",
			scimDetail: "request validation failed",
			matched:    true,
		}
	case invalidJSON:
		return domainErrorSpec{
			status:     http.StatusBadRequest,
			code:       apperror.CodeInvalidRequest,
			message:    "invalid JSON payload",
			scimType:   "invalidSyntax",
			scimDetail: "invalid JSON payload",
			matched:    true,
		}
	default:
		return spec
	}
}

func writeError(c *gin.Context, err error) {
	spec := classifyDomainError(err)
	if spec.code == apperror.CodeRateLimited && c.Writer.Header().Get("Retry-After") == "" {
		c.Header("Retry-After", "60")
	}
	response := gin.H{"error": spec.code}
	switch {
	case spec.message != "":
		response["message"] = spec.message
	case spec.status >= http.StatusBadRequest && spec.status < http.StatusInternalServerError && err != nil:
		response["message"] = err.Error()
	}
	c.Set(errorCodeCtxKey, spec.code)
	c.AbortWithStatusJSON(spec.status, response)
}

// sseErrorData produces a sanitized SSE error event payload using the shared
// domain error classifier so internal/DB errors never leak raw details over SSE.
func sseErrorData(err error) map[string]any {
	spec := classifyDomainError(err)
	message := spec.message
	if message == "" {
		switch {
		case spec.status >= http.StatusBadRequest && spec.status < http.StatusInternalServerError && err != nil:
			message = err.Error()
		case spec.status == http.StatusGatewayTimeout:
			message = "request timed out"
		default:
			message = "internal server error"
		}
	}
	return map[string]any{
		"code":    spec.code,
		"message": message,
	}
}
