package api_test

// TODO: refactor there test to use our internal HTTP testing package.

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futurehomeno/cliffhanger/router"
	"github.com/futurehomeno/fimpgo/fimptype"
	"github.com/michalkurzeja/go-clock"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/futurehomeno/edge-easee-adapter/internal/api"
	"github.com/futurehomeno/edge-easee-adapter/internal/model"
	"github.com/futurehomeno/edge-easee-adapter/internal/test"
)

func TestClient_Login(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		username         string
		password         string
		serverHandler    http.Handler
		forceServerError bool
		want             *model.Credentials
		wantErr          bool
	}{
		{
			name:     "successful call to Easee API",
			username: "test",
			password: "example",
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/accounts/login",
				requestBody:   `{"userName":"test","password":"example"}`,
				requestHeaders: map[string]string{
					"Content-Type": "application/*+json",
				},
				responseCode: http.StatusOK,
				responseBody: `{"accessToken":"access-token","expiresIn":86400,"accessClaims":["User"],"tokenType":"Bearer","refreshToken":"refresh-token"}`,
			}),
			want: &model.Credentials{
				AccessToken: "access-token",
				ExpiresIn:   86400,
				AccessClaims: []string{
					"User",
				},
				TokenType:    "Bearer",
				RefreshToken: "refresh-token",
			},
		},
		{
			name:     "response code != 200",
			username: "test",
			password: "example",
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/accounts/login",
				requestBody:   `{"userName":"test","password":"example"}`,
				requestHeaders: map[string]string{
					"Content-Type": "application/*+json",
				},
				responseCode: http.StatusInternalServerError,
			}),
			wantErr: true,
		},
		{
			name:     "failed to unmarshal the response",
			username: "test",
			password: "example",
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/accounts/login",
				requestBody:   `{"userName":"test","password":"example"}`,
				requestHeaders: map[string]string{
					"Content-Type": "application/*+json",
				},
				responseCode: http.StatusOK,
				responseBody: `{"field1":1,"field2":2}`,
			}),
			wantErr: true,
		},
		{
			name:             "http client error",
			username:         "test",
			password:         "example",
			forceServerError: true,
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := httptest.NewServer(tt.serverHandler)

			t.Cleanup(func() {
				s.Close()
			})

			if tt.forceServerError {
				s.Close()
			}

			httpClient := &http.Client{Timeout: 3 * time.Second}
			c := api.NewHTTPClient(httpClient, s.URL)

			got, err := c.Login(tt.username, tt.password)
			if tt.wantErr {
				assert.Error(t, err)

				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestClient_RefreshToken(t *testing.T) {
	testCases := []struct {
		name          string
		baseURLAdj    string
		responseData  string
		statusCode    int
		errorContains string
		expectedCreds model.Credentials
	}{
		{
			name:          "should fail due to invalid url",
			baseURLAdj:    "invalid",
			errorContains: "failed to create token refresh request",
		},
		{
			name:          "should fail due to 401 error",
			statusCode:    http.StatusUnauthorized,
			errorContains: "token refresh request failed, status code: 401",
		},
		{
			name:          "should fail when invalid body",
			responseData:  "string",
			statusCode:    http.StatusOK,
			errorContains: "could not read token",
		},
		{
			name:          "should form valid credentials",
			responseData:  `{"accessToken":"access","refreshToken":"refresh"}`,
			statusCode:    http.StatusOK,
			expectedCreds: model.Credentials{RefreshToken: "refresh", AccessToken: "access"},
		},
	}

	for _, v := range testCases {
		t.Run(v.name, func(t *testing.T) {
			handler := func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(v.statusCode)
				_, _ = w.Write([]byte(v.responseData))
			}

			server := httptest.NewServer(http.HandlerFunc(handler))
			defer server.Close()

			client := api.NewHTTPClient(server.Client(), server.URL+v.baseURLAdj)
			creds, err := client.RefreshToken("", "")

			if v.errorContains != "" {
				assert.Contains(t, err.Error(), v.errorContains)
				assert.Nil(t, creds)
			} else {
				assert.Equal(t, v.expectedCreds, *creds)
			}
		})
	}
}

func TestClient_LogsAccessTokenLifetime(t *testing.T) {
	hook := logtest.NewLocal(log.StandardLogger())
	t.Cleanup(hook.Reset)

	expiresAt := time.Now().Add(time.Hour)
	refreshExpiresAt := time.Now().Add(20 * time.Hour)
	body := fmt.Sprintf(`{"accessToken":%q,"expiresIn":3600,"refreshToken":%q}`, jwtWithExpiry(expiresAt), jwtWithExpiry(refreshExpiresAt))
	want := "[auth] Access token expiresIn=3600s expiresAt=" + expiresAt.Format(time.RFC3339) +
		" refreshExpiresAt=" + refreshExpiresAt.Format(time.RFC3339)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)

	client := api.NewHTTPClient(server.Client(), server.URL)

	for name, call := range map[string]func() (*model.Credentials, error){
		"login":   func() (*model.Credentials, error) { return client.Login("user", "password") },
		"refresh": func() (*model.Credentials, error) { return client.RefreshToken("access", "refresh") },
	} {
		t.Run(name, func(t *testing.T) {
			hook.Reset()

			_, err := call()
			require.NoError(t, err)

			entry := hook.LastEntry()
			require.NotNil(t, entry)
			assert.Equal(t, log.InfoLevel, entry.Level)
			assert.Equal(t, want, entry.Message)
		})
	}
}

func TestClient_LogsDeprecationHeaders(t *testing.T) {
	hook := logtest.NewLocal(log.StandardLogger())
	t.Cleanup(hook.Reset)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/config"):
			w.Header().Set("Deprecation", "@1767225600")
			w.Header().Set("Sunset", "Fri, 01 Jan 2027 00:00:00 GMT")
			w.Header().Set("Link", `<https://api.easee.com/api/v2/config>; rel="successor-version"`)
		case strings.HasSuffix(r.URL.Path, "/settings"):
			w.Header().Set("Sunset", "Fri, 01 Jan 2027 00:00:00 GMT")
			w.WriteHeader(http.StatusAccepted)
		case r.URL.Path == "/api/accounts/profile":
			http.Redirect(w, r, "/api/accounts/me", http.StatusMovedPermanently)

			return
		case r.URL.Path == "/api/accounts/me":
			w.Header().Set("Deprecation", "@1767225600")
		}

		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(server.Close)

	client := api.NewHTTPClient(server.Client(), server.URL)

	_, err := client.ChargerConfig(test.AccessToken, "XX12345")
	require.NoError(t, err)
	_, err = client.ChargerConfig(test.AccessToken, "YY67890")
	require.NoError(t, err)
	_, err = client.ChargerSiteInfo(test.AccessToken, "XX12345")
	require.NoError(t, err)
	require.NoError(t, client.UpdateMaxCurrent(test.AccessToken, "XX12345", 16))
	require.NoError(t, client.Ping(test.AccessToken))

	var got []string
	for _, entry := range hook.AllEntries() {
		assert.Equal(t, log.WarnLevel, entry.Level)
		got = append(got, entry.Message)
	}

	assert.Equal(t, []string{
		`[api] Easee flags GET /api/chargers/{id}/config deprecated: Deprecation=@1767225600 Sunset=Fri, 01 Jan 2027 00:00:00 GMT Link=<https://api.easee.com/api/v2/config>; rel="successor-version"`,
		`[api] Easee flags POST /api/chargers/{id}/settings deprecated: Deprecation= Sunset=Fri, 01 Jan 2027 00:00:00 GMT Link=`,
		`[api] Easee flags GET /api/accounts/me deprecated: Deprecation=@1767225600 Sunset= Link=`,
	}, got)
}

func TestClient_UpdateMaxCurrent(t *testing.T) {
	clock.Mock(time.Date(2022, time.September, 10, 8, 0o0, 12, 0o0, time.UTC))

	t.Cleanup(func() {
		clock.Restore()
	})

	tests := []struct {
		name             string
		chargerID        string
		accessToken      string
		serverHandler    http.Handler
		forceServerError bool
		current          float64
		wantErr          bool
	}{
		{
			name:        "successful call to Easee API",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, []call{
				{
					requestMethod: http.MethodPost,
					requestPath:   "/api/chargers/XX12345/settings",
					requestBody:   `{"maxChargerCurrent":10}`,
					requestHeaders: map[string]string{
						"Authorization": "Bearer test.access.token",
					},
					responseCode: http.StatusAccepted,
				},
			}...),
			current: 10,
		},
		{
			name:        "response code != 200",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/chargers/XX12345/settings",
				requestBody:   `{"maxChargerCurrent":10}`,
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusInternalServerError,
			}),
			current: 10,
			wantErr: true,
		},
		{
			name:             "http client error",
			chargerID:        test.ChargerID,
			accessToken:      test.AccessToken,
			forceServerError: true,
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(tt.serverHandler)

			t.Cleanup(func() {
				s.Close()
			})

			if tt.forceServerError {
				s.Close()
			}

			httpClient := &http.Client{Timeout: 3 * time.Second}
			c := api.NewHTTPClient(httpClient, s.URL)

			err := c.UpdateMaxCurrent(tt.accessToken, tt.chargerID, tt.current)
			if tt.wantErr {
				assert.Error(t, err)

				return
			}

			assert.NoError(t, err)
		})
	}
}

func TestClient_SetPhaseMode(t *testing.T) {
	tests := []struct {
		name             string
		chargerID        string
		accessToken      string
		serverHandler    http.Handler
		forceServerError bool
		phaseMode        int
		wantErr          bool
	}{
		{
			name:        "successful call to Easee API",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/chargers/XX12345/commands/set_phase_mode",
				requestBody:   `{"phaseMode":1}`,
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusOK,
			}),
			phaseMode: 1,
		},
		{
			name:        "accepted is a valid response too",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/chargers/XX12345/commands/set_phase_mode",
				requestBody:   `{"phaseMode":2}`,
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusAccepted,
			}),
			phaseMode: 2,
		},
		{
			name:        "unexpected response code",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/chargers/XX12345/commands/set_phase_mode",
				requestBody:   `{"phaseMode":1}`,
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusInternalServerError,
			}),
			phaseMode: 1,
			wantErr:   true,
		},
		{
			name:             "http client error",
			chargerID:        test.ChargerID,
			accessToken:      test.AccessToken,
			forceServerError: true,
			phaseMode:        1,
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(tt.serverHandler)

			t.Cleanup(func() {
				s.Close()
			})

			if tt.forceServerError {
				s.Close()
			}

			c := api.NewHTTPClient(&http.Client{Timeout: 3 * time.Second}, s.URL)

			err := c.SetPhaseMode(tt.accessToken, tt.chargerID, tt.phaseMode)
			if tt.wantErr {
				assert.Error(t, err)

				return
			}

			assert.NoError(t, err)
		})
	}
}

func TestClient_SetCableAlwaysLocked(t *testing.T) {
	tests := []struct {
		name             string
		chargerID        string
		accessToken      string
		serverHandler    http.Handler
		forceServerError bool
		locked           bool
		wantErr          bool
	}{
		{
			name:        "successful call to Easee API",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/chargers/XX12345/commands/lock_state",
				requestBody:   `{"state":true}`,
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusOK,
			}),
			locked: true,
		},
		{
			name:        "accepted is a valid response too",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/chargers/XX12345/commands/lock_state",
				requestBody:   `{"state":false}`,
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusAccepted,
			}),
		},
		{
			name:        "unexpected response code",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/chargers/XX12345/commands/lock_state",
				requestBody:   `{"state":true}`,
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusInternalServerError,
			}),
			locked:  true,
			wantErr: true,
		},
		{
			name:             "http client error",
			chargerID:        test.ChargerID,
			accessToken:      test.AccessToken,
			forceServerError: true,
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(tt.serverHandler)

			t.Cleanup(func() {
				s.Close()
			})

			if tt.forceServerError {
				s.Close()
			}

			c := api.NewHTTPClient(&http.Client{Timeout: 3 * time.Second}, s.URL)

			err := c.SetCableAlwaysLocked(tt.accessToken, tt.chargerID, tt.locked)
			if tt.wantErr {
				assert.Error(t, err)

				return
			}

			assert.NoError(t, err)
		})
	}
}

func TestClient_UpdateDynamicCurrent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		chargerID        string
		accessToken      string
		serverHandler    http.Handler
		forceServerError bool
		current          float64
		wantErr          bool
	}{
		{
			name:        "successful call to Easee API",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, []call{
				{
					requestMethod: http.MethodPost,
					requestPath:   "/api/chargers/XX12345/commands/set_dynamic_charger_current",
					requestBody:   `{"amps":10,"minutes":0}`,
					requestHeaders: map[string]string{
						"Authorization": "Bearer test.access.token",
					},
					responseCode: http.StatusOK,
				},
			}...),
			current: 10,
		},
		{
			name:        "Easee answers 202",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/chargers/XX12345/commands/set_dynamic_charger_current",
				requestBody:   `{"amps":10,"minutes":0}`,
				responseCode:  http.StatusAccepted,
			}),
			current: 10,
		},
		{
			name:        "response code != 200",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/chargers/XX12345/commands/set_dynamic_charger_current",
				requestBody:   `{"amps":10,"minutes":0}`,
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusInternalServerError,
			}),
			current: 10,
			wantErr: true,
		},
		{
			name:             "http client error",
			chargerID:        test.ChargerID,
			accessToken:      test.AccessToken,
			forceServerError: true,
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(tt.serverHandler)

			t.Cleanup(func() {
				s.Close()
			})

			if tt.forceServerError {
				s.Close()
			}

			httpClient := &http.Client{Timeout: 3 * time.Second}
			c := api.NewHTTPClient(httpClient, s.URL)

			err := c.UpdateDynamicCurrent(tt.accessToken, tt.chargerID, tt.current)
			if tt.wantErr {
				assert.Error(t, err)

				return
			}

			assert.NoError(t, err)
		})
	}
}

func TestClient_StopCharging(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		chargerID        string
		accessToken      string
		serverHandler    http.Handler
		forceServerError bool
		wantErr          bool
	}{
		{
			name:        "successful call to Easee API",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, []call{
				{
					requestMethod: http.MethodPost,
					requestPath:   "/api/chargers/XX12345/commands/pause_charging",
					requestHeaders: map[string]string{
						"Authorization": "Bearer test.access.token",
					},
					responseCode: http.StatusAccepted,
				},
			}...),
		},
		{
			name:        "response code != 200",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodPost,
				requestPath:   "/api/chargers/XX12345/commands/pause_charging",
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusInternalServerError,
			}),
			wantErr: true,
		},
		{
			name:             "http client error",
			chargerID:        test.ChargerID,
			accessToken:      test.AccessToken,
			forceServerError: true,
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(tt.serverHandler)

			t.Cleanup(func() {
				s.Close()
			})

			if tt.forceServerError {
				s.Close()
			}

			httpClient := &http.Client{Timeout: 3 * time.Second}
			c := api.NewHTTPClient(httpClient, s.URL)

			err := c.StopCharging(tt.accessToken, tt.chargerID)
			if tt.wantErr {
				assert.Error(t, err)

				return
			}

			assert.NoError(t, err)
		})
	}
}

func TestClient_ChargerConfig(t *testing.T) {
	clock.Mock(time.Date(2022, time.September, 10, 8, 0o0, 12, 0o0, time.UTC))

	t.Cleanup(func() {
		clock.Restore()
	})

	tests := []struct {
		name             string
		chargerID        string
		accessToken      string
		serverHandler    http.Handler
		forceServerError bool
		want             *model.ChargerConfig
		wantErr          bool
	}{
		{
			name:        "successful call to Easee API",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodGet,
				requestPath:   "/api/chargers/XX12345/config",
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusOK,
				responseBody: `{"maxChargerCurrent":32, "detectedPowerGridType":1}`,
			}),
			want: &model.ChargerConfig{
				DetectedPowerGridType: 1,
			},
		},
		{
			// GridTypeNotYetDetected is 0, so a charger that has not detected its grid yet
			// answers all-zero. That used to be rejected as "does not contain expected
			// data", and the charger's thing was then never created at all.
			name:        "grid type not yet detected",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodGet,
				requestPath:   "/api/chargers/XX12345/config",
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusOK,
				responseBody: `{"detectedPowerGridType":0,"phaseMode":0}`,
			}),
			want: &model.ChargerConfig{},
		},
		{
			name:        "response code != 200",
			chargerID:   test.ChargerID,
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodGet,
				requestPath:   "/api/chargers/XX12345/config",
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusInternalServerError,
			}),
			wantErr: true,
		},
		{
			name:             "http client error",
			chargerID:        test.ChargerID,
			accessToken:      test.AccessToken,
			forceServerError: true,
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(tt.serverHandler)

			t.Cleanup(func() {
				s.Close()
			})

			if tt.forceServerError {
				s.Close()
			}

			httpClient := &http.Client{Timeout: 3 * time.Second}
			c := api.NewHTTPClient(httpClient, s.URL)

			got, err := c.ChargerConfig(tt.accessToken, tt.chargerID)
			if tt.wantErr {
				assert.Error(t, err)

				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestClient_Ping(t *testing.T) {
	clock.Mock(time.Date(2022, time.September, 10, 8, 0o0, 12, 0o0, time.UTC))

	t.Cleanup(func() {
		clock.Restore()
	})

	tests := []struct {
		name             string
		accessToken      string
		serverHandler    http.Handler
		forceServerError bool
		wantErr          bool
		wantCode         fimptype.ErrorCodeT
	}{
		{
			name:        "successful call to Easee API",
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodGet,
				requestPath:   "/api/accounts/profile",
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusOK,
				responseBody: `{"userId":1,"eMail":"user@example.com"}`,
			}),
		},
		{
			name:        "response code != 200",
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodGet,
				requestPath:   "/api/accounts/profile",
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusInternalServerError,
			}),
			wantErr: true,
		},
		{
			name:        "token refused",
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodGet,
				requestPath:   "/api/accounts/profile",
				responseCode:  http.StatusUnauthorized,
			}),
			wantErr:  true,
			wantCode: fimptype.ErrorCodeUnauthorized,
		},
		{
			name:        "access forbidden",
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodGet,
				requestPath:   "/api/accounts/profile",
				responseCode:  http.StatusForbidden,
			}),
			wantErr:  true,
			wantCode: fimptype.ErrorCodeUnauthorized,
		},
		{
			name:        "body does not decode",
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodGet,
				requestPath:   "/api/accounts/profile",
				responseCode:  http.StatusOK,
				responseBody:  `<html>`,
			}),
			wantErr: true,
		},
		{
			name:             "http client error",
			accessToken:      test.AccessToken,
			forceServerError: true,
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(tt.serverHandler)

			t.Cleanup(func() {
				s.Close()
			})

			if tt.forceServerError {
				s.Close()
			}

			httpClient := &http.Client{Timeout: 3 * time.Second}
			c := api.NewHTTPClient(httpClient, s.URL)

			err := c.Ping(tt.accessToken)
			if tt.wantErr {
				assert.Error(t, err)

				if tt.wantCode != "" {
					var coded *router.Error
					require.ErrorAs(t, err, &coded)
					assert.Equal(t, tt.wantCode, coded.Code)
				}

				return
			}

			assert.NoError(t, err)
		})
	}
}

func TestClient_Chargers(t *testing.T) {
	clock.Mock(time.Date(2022, time.September, 10, 8, 0o0, 12, 0o0, time.UTC))

	t.Cleanup(func() {
		clock.Restore()
	})

	tests := []struct {
		name             string
		accessToken      string
		serverHandler    http.Handler
		forceServerError bool
		want             []model.Charger
		wantErr          bool
	}{
		{
			name:        "successful call to Easee API",
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodGet,
				requestPath:   "/api/chargers",
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusOK,
				responseBody: `[{"id":"XX12345","name":"XX12345","color":4,"createdOn":"2021-09-22T12:01:43.299176",
				"updatedOn":"2022-01-13T12:33:03.232669","backPlate":null,"levelOfAccess":1,"productCode":1}]`,
			}),
			want: []model.Charger{
				{
					ID:            test.ChargerID,
					Name:          test.ChargerID,
					Color:         4,
					CreatedOn:     "2021-09-22T12:01:43.299176",
					UpdatedOn:     "2022-01-13T12:33:03.232669",
					BackPlate:     model.BackPlate{},
					LevelOfAccess: 1,
					ProductCode:   1,
				},
			},
		},
		{
			name:        "response code != 200",
			accessToken: test.AccessToken,
			serverHandler: newTestHandler(t, call{
				requestMethod: http.MethodGet,
				requestPath:   "/api/chargers",
				requestHeaders: map[string]string{
					"Authorization": "Bearer test.access.token",
				},
				responseCode: http.StatusInternalServerError,
			}),
			wantErr: true,
		},
		{
			name:             "http client error",
			accessToken:      test.AccessToken,
			forceServerError: true,
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(tt.serverHandler)

			t.Cleanup(func() {
				s.Close()
			})

			if tt.forceServerError {
				s.Close()
			}

			httpClient := &http.Client{Timeout: 3 * time.Second}
			c := api.NewHTTPClient(httpClient, s.URL)

			got, err := c.Chargers(tt.accessToken)
			if tt.wantErr {
				assert.Error(t, err)

				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

type call struct {
	requestMethod  string
	requestPath    string
	requestHeaders map[string]string
	requestBody    string

	responseCode int
	responseBody string
}

type testHandler struct {
	testingT       *testing.T
	calls          []call
	currentCallIdx int
}

func newTestHandler(t *testing.T, calls ...call) http.Handler {
	t.Helper()

	return &testHandler{
		testingT: t,
		calls:    calls,
	}
}

func (t *testHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	call := t.calls[t.currentCallIdx]
	t.currentCallIdx++

	if r.Method != call.requestMethod {
		t.testingT.Fatalf("request method mismatch: want: %s, got: %s", call.requestMethod, r.Method)
	}

	if r.URL.EscapedPath() != call.requestPath {
		t.testingT.Fatalf("request path mismatch: want: %s, got: %s", call.requestPath, r.URL.Path)
	}

	if len(call.requestHeaders) != 0 {
		for k, v := range call.requestHeaders {
			got := r.Header.Get(k)

			if v != got {
				t.testingT.Fatalf("expected request header not found: header name: %s", k)
			}
		}
	}

	defer func() { _ = r.Body.Close() }()

	b, err := io.ReadAll(r.Body)
	assert.NoError(t.testingT, err)

	if bodyString := string(b); bodyString != call.requestBody {
		t.testingT.Fatalf("incorrect request body: want: %s, got: %s", call.requestBody, bodyString)
	}

	w.WriteHeader(call.responseCode)
	_, err = w.Write([]byte(call.responseBody))
	assert.NoError(t.testingT, err)
}

// Pacing lives in the controller's per-charger channel, so the client must pass every write
// through: a second write or a stop right behind the first is the channel's decision, not the
// client's to refuse.
func TestClient_UpdateDynamicCurrent_IsNotThrottled(t *testing.T) {
	t.Parallel()

	var calls int

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++

		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(s.Close)

	c := api.NewHTTPClient(s.Client(), s.URL)

	require.NoError(t, c.UpdateDynamicCurrent("token", "test-charger", 16))
	require.NoError(t, c.UpdateDynamicCurrent("token", "test-charger", 10), "a second write right behind the first reaches the server")
	require.NoError(t, c.StopCharging("token", "test-charger"), "a stop right behind a write reaches the server")
	assert.Equal(t, 3, calls)
}

func TestClient_FailureIsCodedAndNotLogged(t *testing.T) { //nolint:paralleltest // Swaps the global logger.
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)

	for status, code := range map[int]fimptype.ErrorCodeT{
		http.StatusUnauthorized:        fimptype.ErrorCodeUnauthorized,
		http.StatusNotFound:            fimptype.ErrorCodeNotFound,
		http.StatusBadRequest:          fimptype.ErrorCodeDeviceRefused,
		http.StatusTooManyRequests:     fimptype.ErrorCodeRateLimited,
		http.StatusInternalServerError: fimptype.ErrorCodeUnavailable,
		0:                              fimptype.ErrorCodeUnavailable,
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("secret body"))
		}))
		if status == 0 {
			s.Close()
		}

		err := api.NewHTTPClient(&http.Client{Timeout: 3 * time.Second}, s.URL).StopCharging(test.AccessToken, test.ChargerID)
		s.Close()

		var coded *router.Error
		require.ErrorAs(t, err, &coded, "status %d", status)
		assert.Equal(t, code, coded.Code, "status %d", status)
		assert.NotContains(t, coded.Msg, "XX12345")
		assert.NotContains(t, coded.Msg, "secret body")
		assert.NotContains(t, coded.Msg, "://")
		assert.Contains(t, err.Error(), s.URL, "status %d: the log keeps the URL", status)
	}

	assert.Empty(t, hook.AllEntries())
}

func TestClient_FailureWithALongBodyKeepsTheConnection(t *testing.T) {
	t.Parallel()

	var conns atomic.Int32

	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	s.Start()
	t.Cleanup(s.Close)

	c := api.NewHTTPClient(s.Client(), s.URL)

	require.Error(t, c.StopCharging(test.AccessToken, test.ChargerID))
	require.Error(t, c.StopCharging(test.AccessToken, test.ChargerID))
	assert.Equal(t, int32(1), conns.Load())
}

func TestClient_FailureCauseKeepsTheBodyReadError(t *testing.T) {
	t.Parallel()

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("partial"))
	}))
	defer s.Close()

	err := api.NewHTTPClient(&http.Client{Timeout: 3 * time.Second}, s.URL).StopCharging(test.AccessToken, test.ChargerID)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "partial")
	assert.Contains(t, err.Error(), "unexpected EOF")
}
