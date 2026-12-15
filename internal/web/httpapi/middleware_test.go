package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	webscheduler "renart/internal/web/scheduler"
	"renart/internal/web/service"
)

func TestRequestLoggerRecordsResponseSize(t *testing.T) {
	t.Parallel()

	core, observed := observer.New(zap.InfoLevel)
	handler := RequestLogger(zap.New(core))(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusCreated)
		_, _ = writer.Write([]byte("hello"))
	}))

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/example", nil))

	require.Equal(t, http.StatusCreated, response.Code)
	entries := observed.FilterMessage("http").All()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	assert.EqualValues(t, 5, fields["response_bytes"])
}

func TestSessionTokenAuthenticatesCLIRunOrigin(t *testing.T) {
	t.Parallel()
	var origin webscheduler.RunTrigger
	handler := SameOriginGuardWithToken("server-secret")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin = service.ExecutionOrigin(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodPost, "/api/run", nil)
	request.Header.Set("X-Renart-Token", "server-secret")
	request.Header.Set("X-Renart-UI-Execution-Origin", "manual")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	assert.Equal(t, http.StatusNoContent, response.Code)
	assert.Equal(t, webscheduler.RunTriggerCLI, origin)
}

func TestSameOriginBrowserCanMarkManualRunOrigin(t *testing.T) {
	t.Parallel()
	var origin webscheduler.RunTrigger
	handler := SameOriginGuardWithToken("server-secret")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin = service.ExecutionOrigin(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/run", nil)
	request.Header.Set("Origin", "http://127.0.0.1:5173")
	request.Header.Set("X-Renart-UI-Execution-Origin", "manual")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	assert.Equal(t, http.StatusNoContent, response.Code)
	assert.Equal(t, webscheduler.RunTriggerManual, origin)
}

func TestHeaderWithoutBrowserOriginCannotMarkManualRunOrigin(t *testing.T) {
	t.Parallel()
	var origin webscheduler.RunTrigger
	handler := SameOriginGuardWithToken("server-secret")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin = service.ExecutionOrigin(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/run", nil)
	request.Header.Set("X-Renart-UI-Execution-Origin", "manual")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	assert.Equal(t, http.StatusNoContent, response.Code)
	assert.Equal(t, webscheduler.RunTriggerAPI, origin)
}

func TestOrdinaryHTTPRunOriginRemainsAPI(t *testing.T) {
	t.Parallel()
	var origin webscheduler.RunTrigger
	handler := SameOriginGuardWithToken("server-secret")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin = service.ExecutionOrigin(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/run", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	assert.Equal(t, http.StatusNoContent, response.Code)
	assert.Equal(t, webscheduler.RunTriggerAPI, origin)
}

func TestGuardRejectsDNSRebindingHosts(t *testing.T) {
	t.Parallel()
	handler := SameOriginGuardWithToken("server-secret")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		name, method, host, origin string
		status                     int
	}{
		// A page on a rebound name is "same origin" with the server, so the
		// Origin check alone lets it through; Host gives it away.
		{"rebound read", http.MethodGet, "rebound.example:3000", "", http.StatusForbidden},
		{"rebound event stream", http.MethodGet, "rebound.example:3000", "http://rebound.example:3000", http.StatusForbidden},
		{"rebound write", http.MethodPost, "rebound.example:3000", "http://rebound.example:3000", http.StatusForbidden},
		{"rebound name without port", http.MethodGet, "rebound.example", "", http.StatusForbidden},
		{"localhost", http.MethodPost, "localhost:3000", "http://localhost:3000", http.StatusNoContent},
		{"localhost with trailing dot", http.MethodGet, "localhost.:3000", "", http.StatusNoContent},
		{"name under localhost", http.MethodPost, "renart.localhost:3000", "http://renart.localhost:3000", http.StatusNoContent},
		{"loopback IPv4", http.MethodPost, "127.0.0.1:3000", "http://127.0.0.1:3000", http.StatusNoContent},
		{"loopback IPv6", http.MethodPost, "[::1]:3000", "http://[::1]:3000", http.StatusNoContent},
		{"LAN IP literal", http.MethodGet, "192.0.2.10:3000", "", http.StatusNoContent},
		{"Vite dev proxy", http.MethodPost, "127.0.0.1:3000", "http://localhost:5173", http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			request := httptest.NewRequest(tc.method, "/api/workspace", nil)
			request.Host = tc.host
			if tc.origin != "" {
				request.Header.Set("Origin", tc.origin)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			assert.Equal(t, tc.status, response.Code)
		})
	}
}

func TestGuardLetsSessionTokenClientsUseAnyHost(t *testing.T) {
	t.Parallel()
	handler := SameOriginGuardWithToken("server-secret")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodPost, "/api/run", nil)
	request.Host = "tunnel.example:3000"
	request.Header.Set("X-Renart-Token", "server-secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	assert.Equal(t, http.StatusNoContent, response.Code)
}

func TestGuardLeavesHostToAccessAuth(t *testing.T) {
	t.Parallel()
	opts := AccessOptions{SessionToken: "server-secret", AccessToken: "access-token-that-is-long-enough"}
	handler := SameOriginGuardWithOptions(opts)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	// Behind a reverse proxy the Host is the public name; the sign-in
	// cookie, not the Host, decides.
	signedIn := httptest.NewRequest(http.MethodGet, "/api/workspace", nil)
	signedIn.Host = "renart.example"
	signedIn.AddCookie(&http.Cookie{Name: defaultAccessCookieName, Value: accessCookieValue(opts.AccessToken)})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, signedIn)
	assert.Equal(t, http.StatusNoContent, response.Code)

	anonymous := httptest.NewRequest(http.MethodGet, "/api/workspace", nil)
	anonymous.Host = "rebound.example:3000"
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, anonymous)
	assert.Equal(t, http.StatusUnauthorized, response.Code)
}
