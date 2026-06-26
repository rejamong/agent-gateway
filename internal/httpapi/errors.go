package httpapi

import (
	"net/http"

	"agent-gateway/internal/gateway"
)

// httpStatus maps a stable error code to an HTTP status. client_cancelled has no
// meaningful status (the client is gone); we use 499 internally for logging.
func httpStatus(code gateway.ErrorCode) int {
	switch code {
	case gateway.ErrBadRequest:
		return http.StatusBadRequest // 400
	case gateway.ErrUnauthorized:
		return http.StatusUnauthorized // 401
	case gateway.ErrAuthExpired:
		return http.StatusUnauthorized // 401
	case gateway.ErrRateLimited:
		return http.StatusTooManyRequests // 429
	case gateway.ErrQuotaExceeded:
		return http.StatusPaymentRequired // 402
	case gateway.ErrTimeout:
		return http.StatusGatewayTimeout // 504
	case gateway.ErrOverloaded:
		return http.StatusServiceUnavailable // 503
	case gateway.ErrOutputTooLarge:
		return http.StatusBadGateway // 502
	case gateway.ErrClientCancelled:
		return 499 // client closed request (nginx convention)
	case gateway.ErrToolFailed:
		return http.StatusBadGateway // 502
	default:
		return http.StatusInternalServerError // 500
	}
}
