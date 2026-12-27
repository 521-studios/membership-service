package auth

import (
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwt"
)

func TestServicesClient(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	s := Services{Verifier: tp.verifier(t), Audience: "membership-test-svc"}
	mint := func(aud, scope string, ttl time.Duration) string {
		return tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			b = b.Audience([]string{aud}).Expiration(time.Now().Add(ttl))
			if scope != "" {
				b = b.Claim("scope", scope)
			}
			return b
		})
	}
	const ok, scoped, refused = "ok", "scoped", "refused"
	for _, tc := range []struct {
		name, token, scope, want string
	}{
		{"read", mint("membership-test-svc", "dice:roll mem:read", 5*time.Minute), "mem:read", ok},
		{"write", mint("membership-test-svc", "mem:write", 5*time.Minute), "mem:write", ok},
		{"write doesn't include read", mint("membership-test-svc", "mem:write", 5*time.Minute), "mem:read", scoped},
		{"read doesn't include write", mint("membership-test-svc", "mem:read", 5*time.Minute), "mem:write", scoped},
		{"no token", "", "mem:read", refused},
		{"garbage", "nope", "mem:read", refused},
		{"other audience", mint("dice-test-svc", "mem:read", 5*time.Minute), "mem:read", refused},
		{"no exp", tp.mintNoExp(t, "membership-test-svc"), "mem:read", refused},
		{"lives too long", mint("membership-test-svc", "mem:read", time.Hour), "mem:read", refused},
		{"expired", mint("membership-test-svc", "mem:read", -time.Hour), "mem:read", refused},
	} {
		r := httptest.NewRequest("GET", "/api/membership/games", nil)
		if tc.token != "" {
			r.Header.Set(ServiceTokenHeader, tc.token)
		}
		client, err := s.Client(r, tc.scope)
		var se *ScopeError
		switch tc.want {
		case ok:
			if err != nil || client != "42" {
				t.Errorf("%s: %q %v", tc.name, client, err)
			}
		case scoped:
			if !errors.As(err, &se) || se.Scope != tc.scope || !errors.Is(err, ErrUnauthorized) {
				t.Errorf("%s: %v, want ScopeError", tc.name, err)
			}
		case refused:
			if errors.As(err, &se) || !errors.Is(err, ErrUnauthorized) {
				t.Errorf("%s: %v, want refused", tc.name, err)
			}
		}
	}
	if _, err := (Services{}).Client(httptest.NewRequest("GET", "/", nil), "mem:read"); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("unconfigured: %v", err)
	}
}
