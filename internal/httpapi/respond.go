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

func writeError(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	code := apperror.CodeInternal
	var syntaxError *json.SyntaxError
	var typeError *json.UnmarshalTypeError
	var maxBytesError *http.MaxBytesError
	var validation *apperror.ValidationError
	var fieldErrors validator.ValidationErrors
	fieldValidation := errors.As(err, &fieldErrors)
	invalidJSON := errors.As(err, &syntaxError) || errors.As(err, &typeError) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
	switch {
	case errors.As(err, &maxBytesError):
		// Both the JSON cap and the multipart envelope cap surface through
		// MaxBytesReader; report a stable code instead of a 500.
		status = http.StatusRequestEntityTooLarge
		code = apperror.CodePayloadTooLarge
	case errors.Is(err, apperror.ErrUnauthenticated):
		status = http.StatusUnauthorized
		code = apperror.CodeUnauthenticated
	case errors.Is(err, apperror.ErrPasswordChangeRequired):
		status = http.StatusForbidden
		code = apperror.CodePasswordChangeRequired
	case errors.Is(err, apperror.ErrForbidden):
		status = http.StatusForbidden
		code = apperror.CodeForbidden
	case errors.Is(err, apperror.ErrEgressDenied):
		status = http.StatusForbidden
		code = apperror.CodeEgressDenied
	case errors.Is(err, apperror.ErrDLPBlocked):
		status = http.StatusUnprocessableEntity
		code = apperror.CodeDLPBlocked
	case errors.Is(err, apperror.ErrNotFound):
		status = http.StatusNotFound
		code = apperror.CodeNotFound
	case errors.Is(err, apperror.ErrLegalHoldActive):
		status = http.StatusConflict
		code = apperror.CodeLegalHoldActive
	case errors.Is(err, apperror.ErrConflict):
		status = http.StatusConflict
		code = apperror.CodeConflict
	case errors.Is(err, apperror.ErrNotReady):
		// The resource is readable but its content is not available yet: the
		// client must show a processing/failed state, not partial content.
		status = http.StatusConflict
		code = apperror.CodeNotReady
	case errors.Is(err, apperror.ErrRateLimited):
		status = http.StatusTooManyRequests
		code = apperror.CodeRateLimited
		if c.Writer.Header().Get("Retry-After") == "" {
			c.Header("Retry-After", "60")
		}
	case errors.Is(err, apperror.ErrQuotaExceeded):
		status = http.StatusTooManyRequests
		code = apperror.CodeQuotaExceeded
	case errors.Is(err, apperror.ErrContentUnavailable):
		// The document exists but its stored payload is missing. Do not echo
		// the storage error: it carries the object key.
		status = http.StatusConflict
		code = apperror.CodeContentUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		// The request deadline fired while a dependency was still working. A
		// gateway timeout tells the client to retry rather than treating it as
		// a server bug.
		status = http.StatusGatewayTimeout
		code = apperror.CodeTimeout
	case errors.As(err, &validation), invalidJSON, fieldValidation:
		status = http.StatusBadRequest
		code = apperror.CodeInvalidRequest
	}
	response := gin.H{"error": code}
	switch {
	case fieldValidation:
		// Binding errors carry validator struct/field paths; keep the response
		// stable instead of echoing implementation details.
		response["message"] = "request validation failed"
	case errors.Is(err, apperror.ErrContentUnavailable):
		response["message"] = "document content is unavailable in object storage"
	case status >= http.StatusBadRequest && status < http.StatusInternalServerError && err != nil:
		response["message"] = err.Error()
	}
	c.Set(errorCodeCtxKey, code)
	c.AbortWithStatusJSON(status, response)
}
