package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/sharesub/sharesub/backend/internal/domain"
	"github.com/sharesub/sharesub/backend/internal/openai"
)

func (s *Server) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := bearerToken(r)
		user, err := s.app.Authenticate(r.Context(), token)
		if err != nil {
			writeError(w, domain.ErrUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), userContextKey{}, user)
		ctx = context.WithValue(ctx, tokenContextKey{}, token)
		if user.MustChangePassword && !passwordChangeAllowed(r) {
			writeError(w, domain.ErrPasswordChangeRequired)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func passwordChangeAllowed(r *http.Request) bool {
	return (r.Method == http.MethodGet && r.URL.Path == "/api/me") ||
		(r.Method == http.MethodPatch && r.URL.Path == "/api/me/password") ||
		(r.Method == http.MethodPost && r.URL.Path == "/api/auth/logout")
}
func currentUser(r *http.Request) domain.User {
	return r.Context().Value(userContextKey{}).(domain.User)
}
func bearerToken(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(raw, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(raw, "Bearer "))
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		writeErrorStatus(w, http.StatusBadRequest, "invalid_json", err.Error())
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeErrorStatus(w, http.StatusBadRequest, "invalid_json", "request body must contain one JSON object")
		return false
	}
	return true
}
func writeResult(w http.ResponseWriter, value any, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrMembershipRequired):
		writeErrorStatus(w, 402, "membership_required", err.Error())
	case errors.Is(err, domain.ErrSVIPRequired):
		writeErrorStatus(w, 403, "svip_required", err.Error())
	case errors.Is(err, domain.ErrOwnerLimit):
		writeErrorStatus(w, 409, "owner_limit_reached", err.Error())
	case errors.Is(err, domain.ErrMembershipProduct):
		writeErrorStatus(w, 409, "membership_product_conflict", err.Error())
	case errors.Is(err, domain.ErrPendingMembershipOrder):
		writeErrorStatus(w, 409, "membership_order_pending", err.Error())
	case errors.Is(err, domain.ErrPaymentUnavailable):
		writeErrorStatus(w, 503, "payment_unavailable", err.Error())
	case errors.Is(err, domain.ErrPlanCreationClosed):
		writeErrorStatus(w, http.StatusConflict, "plan_creation_closed", err.Error())
	case errors.Is(err, domain.ErrUnauthorized):
		writeErrorStatus(w, 401, "unauthorized", err.Error())
	case errors.Is(err, domain.ErrForbidden):
		writeErrorStatus(w, 403, "forbidden", err.Error())
	case errors.Is(err, domain.ErrPasswordChangeRequired):
		writeErrorStatus(w, 403, "password_change_required", err.Error())
	case errors.Is(err, domain.ErrEmailVerificationRequired):
		writeErrorStatus(w, 403, "email_verification_required", domain.ErrEmailVerificationRequired.Error())
	case errors.Is(err, domain.ErrEmailVerificationInvalid):
		writeErrorStatus(w, 400, "email_verification_invalid", domain.ErrEmailVerificationInvalid.Error())
	case errors.Is(err, domain.ErrEmailDeliveryUnavailable):
		writeErrorStatus(w, 502, "email_delivery_unavailable", domain.ErrEmailDeliveryUnavailable.Error())
	case errors.Is(err, domain.ErrEmailResendTooSoon):
		writeErrorStatus(w, 429, "email_resend_too_soon", domain.ErrEmailResendTooSoon.Error())
	case errors.Is(err, domain.ErrEmailVerificationLimited):
		writeErrorStatus(w, 429, "email_verification_limited", domain.ErrEmailVerificationLimited.Error())
	case errors.Is(err, domain.ErrNotFound):
		writeErrorStatus(w, 404, "not_found", err.Error())
	case errors.Is(err, domain.ErrAccountAlreadyBound):
		writeErrorStatus(w, 409, "account_already_bound", err.Error())
	case errors.Is(err, domain.ErrQuotaResetUnavailable):
		writeErrorStatus(w, 409, "quota_reset_unavailable", err.Error())
	case errors.Is(err, domain.ErrConflict):
		writeErrorStatus(w, 409, "conflict", err.Error())
	case errors.Is(err, domain.ErrInvalidInput):
		writeErrorStatus(w, 400, "invalid_input", err.Error())
	case errors.Is(err, domain.ErrShareExceeded):
		writeErrorStatus(w, 409, "share_exceeded", err.Error())
	case errors.Is(err, domain.ErrQuotaExhausted):
		writeErrorStatus(w, 429, "quota_exhausted", err.Error())
	case errors.Is(err, domain.ErrAccountUnavailable):
		writeErrorStatus(w, 503, "account_unavailable", err.Error())
	case errors.Is(err, domain.ErrAccountTokenRefresh):
		writeErrorStatus(w, 502, "openai_token_refresh_failed", err.Error())
	case errors.Is(err, domain.ErrNoRouteAvailable):
		writeErrorStatus(w, 503, "no_route_available", err.Error())
	case errors.Is(err, domain.ErrPublicPlanFull):
		writeErrorStatus(w, 409, "public_plan_full", err.Error())
	case errors.Is(err, domain.ErrConcurrencyConfiguration):
		writeErrorStatus(w, 400, "concurrency_configuration_invalid", err.Error())
	case errors.Is(err, domain.ErrMemberConcurrency):
		writeErrorStatus(w, 429, "member_concurrency_limited", err.Error())
	case errors.Is(err, domain.ErrAccountConcurrency):
		writeErrorStatus(w, 429, "account_concurrency_limited", err.Error())
	case errors.Is(err, domain.ErrAccountRateLimited):
		writeErrorStatus(w, 429, "account_rate_limited", err.Error())
	default:
		writeErrorStatus(w, 500, "internal_error", "internal server error")
	}
}
func writeErrorStatus(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
func writeQuotaResetCreditsError(w http.ResponseWriter, err error) {
	var upstreamErr *openai.QuotaResetUpstreamError
	if errors.As(err, &upstreamErr) && upstreamErr.StatusCode == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", retryAfterSeconds(upstreamErr.RetryAfter))
		writeErrorStatus(w, http.StatusTooManyRequests, "quota_reset_credits_rate_limited", "OpenAI quota reset credits query rate limited")
		return
	}
	writeErrorStatus(w, http.StatusBadGateway, "quota_reset_credits_query_failed", "OpenAI quota reset credits query failed")
}

func writeGatewayDomainError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrMembershipRequired):
		writeGatewayErrorStatus(w, http.StatusPaymentRequired, "membership_required", err.Error())
	case errors.Is(err, domain.ErrUnauthorized):
		writeGatewayErrorStatus(w, http.StatusUnauthorized, "authentication_error", err.Error())
	case errors.Is(err, domain.ErrQuotaExhausted):
		writeGatewayErrorStatus(w, http.StatusTooManyRequests, "quota_exhausted", err.Error())
	case errors.Is(err, domain.ErrConcurrencyConfiguration):
		writeGatewayErrorStatus(w, 503, "concurrency_configuration_invalid", err.Error())
	case errors.Is(err, domain.ErrMemberConcurrency):
		writeGatewayErrorStatus(w, 429, "member_concurrency_limited", err.Error())
	case errors.Is(err, domain.ErrAccountConcurrency):
		writeGatewayErrorStatus(w, http.StatusTooManyRequests, "account_concurrency_limited", err.Error())
	case errors.Is(err, domain.ErrAccountRateLimited):
		writeGatewayErrorStatus(w, http.StatusTooManyRequests, "account_rate_limited", err.Error())
	case errors.Is(err, domain.ErrAccountUnavailable):
		writeGatewayErrorStatus(w, http.StatusServiceUnavailable, "account_unavailable", err.Error())
	case errors.Is(err, domain.ErrNoRouteAvailable):
		writeGatewayErrorStatus(w, http.StatusServiceUnavailable, "no_route_available", err.Error())
	default:
		writeGatewayErrorStatus(w, http.StatusInternalServerError, "server_error", "internal server error")
	}
}

func writeGatewayErrorStatus(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"type": code, "code": code, "message": message, "param": nil,
	}})
}

// readGatewayBody extends only the gateway upload deadline and clears it after
// a complete upload. Failed reads retain the deadline so net/http cannot block
// indefinitely draining an incomplete body before sending the error response.
func (s *Server) readGatewayBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(s.gatewayBodyReadTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, err
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		_ = controller.SetReadDeadline(time.Time{})
	}
	return body, err
}

// gatewayBodyReadError distinguishes an actual MaxBytesReader limit breach
// from other failures while consuming the client request stream.  The latter
// can be caused by a disconnect or truncated/invalid transfer and must not be
// reported as a misleading 413.
func gatewayBodyReadError(err error) (status int, code, message string) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		limitMessage := gatewayBodyTooLargeMessage
		if maxErr.Limit == maxTextGatewayBody {
			limitMessage = textGatewayBodyTooLargeMessage
		}
		return http.StatusRequestEntityTooLarge, "request_too_large", limitMessage
	}
	var timeoutErr net.Error
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		return http.StatusRequestTimeout, "request_body_timeout", "Timed out receiving request body; the request has not been forwarded upstream. Check your upload connection or reduce images and attachments in the conversation, then retry."
	}
	return http.StatusBadRequest, "invalid_request_error", "failed to read request body"
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}
func (s *Server) requestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		s.logger.Info("http request", "method", r.Method, "path", r.URL.Path, "duration_ms", time.Since(start).Milliseconds())
	})
}
func (s *Server) recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				s.logger.Error("http panic", "value", recovered)
				writeErrorStatus(w, 500, "internal_error", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
