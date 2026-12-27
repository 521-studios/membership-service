package auth

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ErrUnauthorized wraps every reason a presented credential was refused.
var ErrUnauthorized = errors.New("unauthorized")

// ScopeError is a token that verified but lacks the scope the route needs:
// a 403 insufficient_scope, not a 401. It still wraps ErrUnauthorized.
type ScopeError struct{ Scope string }

func (e *ScopeError) Error() string {
	return fmt.Sprintf("unauthorized: token lacks scope %q", e.Scope)
}
func (e *ScopeError) Unwrap() error { return ErrUnauthorized }

// Services accepts client-credentials tokens for one audience
// (membership-<env>-svc). Every caller of the membership service is a 521
// backend (membership-service.md, stage 1), so nothing else is accepted.
type Services struct {
	Verifier *Verifier // nil refuses every token
	Audience string
}

// Client checks the request's X-Service-Token for scope and returns the
// calling client (the token's sub). mem:write doesn't include mem:read: each
// route names the one scope it needs.
func (s Services) Client(r *http.Request, scope string) (string, error) {
	raw := strings.TrimSpace(r.Header.Get(ServiceTokenHeader))
	if raw == "" {
		return "", fmt.Errorf("%w: send a service token in %s", ErrUnauthorized, ServiceTokenHeader)
	}
	if s.Verifier == nil || s.Audience == "" {
		return "", fmt.Errorf("%w: service tokens aren't configured here", ErrUnauthorized)
	}
	tok, err := s.Verifier.verify(r.Context(), raw, s.Audience)
	switch {
	case errors.Is(err, ErrUnavailable):
		return "", err // never judged: a 500 to retry, not a 401
	case err != nil:
	case tok.Expiration().IsZero(): // jwx accepts a token with no exp
		err = errors.New("service token has no exp")
	case time.Until(tok.Expiration()) > maxServiceTTL:
		err = errors.New("service token lives longer than 5 minutes")
	case tok.Subject() == "":
		err = errors.New("service token has no sub")
	case !hasScope(tok, scope):
		return "", &ScopeError{Scope: scope}
	}
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	return tok.Subject(), nil
}
