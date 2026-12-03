package api_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/futurehomeno/cliffhanger/auth"
	"github.com/futurehomeno/cliffhanger/httpclient"
	"github.com/futurehomeno/cliffhanger/lifecycle"
	"github.com/futurehomeno/fimpgo"
	"github.com/futurehomeno/fimpgo/fimptype"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/futurehomeno/edge-easee-adapter/internal/api"
	"github.com/futurehomeno/edge-easee-adapter/internal/config"
	"github.com/futurehomeno/edge-easee-adapter/internal/model"
	"github.com/futurehomeno/edge-easee-adapter/internal/test/fakes"
	mockapi "github.com/futurehomeno/edge-easee-adapter/internal/test/mocks/api"
	mockedstorage "github.com/futurehomeno/edge-easee-adapter/internal/test/mocks/storage"
)

func TestLogin(t *testing.T) {
	t.Parallel()

	accessToken := jwtWithExpiry(time.Now().Add(time.Hour))
	refreshToken := jwtWithExpiry(time.Now().Add(24 * time.Hour))

	testCases := []struct {
		name          string
		loginError    error
		errorContains string
	}{
		{
			name:          "should return error when login has failed",
			loginError:    errors.New("expected response code to be 200"),
			errorContains: "expected response code to be 200",
		},
		{
			name: "should save tokens to the storage",
		},
	}

	for _, v := range testCases {
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()

			credentials := newCredentialsStore(t, config.Credentials{})

			httpClient := mockapi.NewHTTPClient(t)
			httpClient.On("Login", "user", "pwd").Return(&model.Credentials{
				AccessToken:  accessToken,
				RefreshToken: refreshToken,
			}, v.loginError)

			authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), 0)

			err := authenticator.Login("user", "pwd")

			if v.errorContains != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), v.errorContains)
				assert.True(t, credentials.Credentials().Empty())

				return
			}

			require.NoError(t, err)
			assert.Equal(t, accessToken, credentials.Credentials().AccessToken)
			assert.Equal(t, refreshToken, credentials.Credentials().RefreshToken)
			assert.Equal(t, config.Secret("user"), credentials.Credentials().Username)
			assert.Equal(t, config.Secret("pwd"), credentials.Credentials().Password)
			// Expiry times are derived from the tokens themselves, not from the response.
			assert.False(t, credentials.Credentials().RefreshTokenExpiresAt.IsZero())
		})
	}
}

// TestLoginRejectsEmptyCredentialsWithoutCallingTheAPI pins the guard that keeps a blank
// login off the wire. Easee counts failed logins per account and locks it out for about an
// hour, which then rejects the user's own valid logins too - so an empty password must never
// reach the API. Regression coverage for the zaptec 3.0.3 failure mode.
func TestLoginRejectsEmptyCredentialsWithoutCallingTheAPI(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		userName string
		password string
	}{
		{name: "empty password", userName: "user", password: ""},
		{name: "whitespace password", userName: "user", password: "   "},
		{name: "empty username", userName: "", password: "pwd"},
		{name: "whitespace username", userName: "\t", password: "pwd"},
		{name: "both empty", userName: "", password: ""},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			credentials := newCredentialsStore(t, config.Credentials{})
			// No On("Login") expectation: mockery fails the test if the API is called at all.
			httpClient := mockapi.NewHTTPClient(t)

			authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), 0)

			err := authenticator.Login(tt.userName, tt.password)

			require.ErrorIs(t, err, api.ErrEmptyCredentials)
			assert.True(t, credentials.Credentials().Empty(), "a refused login must not store credentials")
		})
	}
}

// TestLoginFailureByStatusCode pins how each Easee failure reaches the caller. Every non-200
// currently collapses onto one path - no retry policy distinguishes a rate limit (retry later)
// from bad credentials (never retry) from a server fault. This asserts today's behaviour so
// that differentiating them later is a deliberate, visible change.
//
// Known gap, deliberately pinned rather than blessed: a rejection here has no side effects at
// all. cliffhanger only escalates auth loss from the refresh-token path (OnAuthLoss is wired
// into auth.NewAuthenticator), so a login rejected by Easee leaves any existing session in
// place - no credential clearing, no push notification, no cmd.auth.logout. See
// TestLoginRejectionLeavesAnExistingSessionInPlace below. Per RFC 6749 section 5.2 a token
// endpoint answers 400 invalid_grant for bad resource-owner credentials (401 is reserved for
// invalid_client), so 400 is the status that should drive that escalation, not 401.
func TestLoginFailureByStatusCode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		responseCode  int
		responseBody  string
		errorContains string
		rejected      bool
	}{
		{
			name:          "429 rate limited",
			responseCode:  http.StatusTooManyRequests,
			responseBody:  `{"title":"Too many requests","status":429}`,
			errorContains: "status code: 429",
		},
		{
			name:          "400 bad request",
			responseCode:  http.StatusBadRequest,
			responseBody:  `{"title":"Bad credentials","status":400}`,
			errorContains: "status code: 400",
			rejected:      true,
		},
		{
			name:          "500 server error",
			responseCode:  http.StatusInternalServerError,
			responseBody:  `{"title":"oops","status":500}`,
			errorContains: "status code: 500",
		},
		{
			name:          "401 unauthorized",
			responseCode:  http.StatusUnauthorized,
			responseBody:  `{"title":"unauthorized","status":401}`,
			errorContains: "status code: 401",
			rejected:      true,
		},
		{
			name:          "403 forbidden",
			responseCode:  http.StatusForbidden,
			responseBody:  `{"title":"forbidden","status":403}`,
			errorContains: "status code: 403",
			rejected:      true,
		},
		{
			// A 200 carrying no token is a failed login too: without this the adapter would
			// store an empty access token and report itself authenticated.
			name:          "200 without an access token",
			responseCode:  http.StatusOK,
			responseBody:  `{"accessToken":"","refreshToken":"refresh-token"}`,
			errorContains: "no access token",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.responseCode)
				_, _ = w.Write([]byte(tt.responseBody))
			}))
			t.Cleanup(s.Close)

			httpClient := api.NewHTTPClient(s.Client(), s.URL)

			credentials := newCredentialsStore(t, config.Credentials{})
			authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), 0)

			err := authenticator.Login("user", "pwd")

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.errorContains)
			assert.Equal(t, tt.rejected, errors.Is(err, api.ErrInvalidCredentials))
			assert.True(t, credentials.Credentials().Empty(), "a failed login must not store credentials")
		})
	}
}

// TestLoginRejectionLeavesAnExistingSessionInPlace documents a gap rather than endorsing it.
// A user re-logging in with a wrong password gets an error, but the previously stored session
// survives untouched: nothing clears the credentials, notifies, or publishes cmd.auth.logout,
// because that escalation is wired only into cliffhanger's refresh-token path.
//
// Whether an interactive login SHOULD tear down a working session is a product decision - a
// mistyped password arguably must not log the user out. This test exists so that decision is
// made deliberately, and so the current behaviour cannot change unnoticed.
func TestLoginRejectionLeavesAnExistingSessionInPlace(t *testing.T) {
	t.Parallel()

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"bad credentials"}`))
	}))
	t.Cleanup(s.Close)

	httpClient := api.NewHTTPClient(s.Client(), s.URL)

	existing := config.Credentials{AccessToken: "old-access", RefreshToken: "old-refresh"}
	credentials := newCredentialsStore(t, existing)

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), 0)

	require.Error(t, authenticator.Login("user", "wrong-password"))

	assert.False(t, credentials.Credentials().Empty(), "the rejected login leaves the old session in place")
	assert.Equal(t, "old-access", credentials.Credentials().AccessToken)
}

// TestLogoutThenLoginStoresTheNewSession covers the round trip: a logout must leave nothing
// behind that a later login inherits, and the second login's tokens must be the ones that end
// up stored.
func TestLogoutThenLoginStoresTheNewSession(t *testing.T) {
	t.Parallel()

	firstAccess := jwtWithExpiry(time.Now().Add(time.Hour))
	firstRefresh := jwtWithExpiry(time.Now().Add(24 * time.Hour))
	secondAccess := jwtWithExpiry(time.Now().Add(2 * time.Hour))
	secondRefresh := jwtWithExpiry(time.Now().Add(48 * time.Hour))

	credentials := newCredentialsStore(t, config.Credentials{})

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("Login", "user", "pwd").
		Return(&model.Credentials{AccessToken: firstAccess, RefreshToken: firstRefresh}, nil).Once()
	httpClient.On("Login", "other", "other-pwd").
		Return(&model.Credentials{AccessToken: secondAccess, RefreshToken: secondRefresh}, nil).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), 0)

	require.NoError(t, authenticator.Login("user", "pwd"))
	assert.Equal(t, firstAccess, credentials.Credentials().AccessToken)

	require.NoError(t, authenticator.Logout())
	assert.True(t, credentials.Credentials().Empty(), "logout must clear the stored session")

	token, err := authenticator.AccessToken()
	require.Error(t, err, "no token is available while logged out")
	assert.Empty(t, token)

	require.NoError(t, authenticator.Login("other", "other-pwd"))

	assert.Equal(t, secondAccess, credentials.Credentials().AccessToken)
	assert.Equal(t, secondRefresh, credentials.Credentials().RefreshToken, "the first session must not survive the relogin")

	token, err = authenticator.AccessToken()
	require.NoError(t, err)
	assert.Equal(t, secondAccess, token)
}

func TestLoginSurvivesAFailedCredentialsSave(t *testing.T) {
	t.Parallel()

	accessToken := jwtWithExpiry(time.Now().Add(time.Hour))
	refreshToken := jwtWithExpiry(time.Now().Add(24 * time.Hour))

	storage := mockedstorage.NewStorage[*config.Credentials](t)
	storage.On("Model").Return(&config.Credentials{})
	storage.On("Save").Return(errors.New("no space left on device"))

	credentials := config.NewCredentialsStoreWithStorage(storage)

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("Login", "user", "pwd").Return(&model.Credentials{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
	}, nil)

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), 0)

	// The store keeps the tokens in memory when the write fails, so the session works until
	// the next restart. Failing the login instead would mark the app not configured and skip
	// the charger setup over a disk error the next successful save repairs.
	require.NoError(t, authenticator.Login("user", "pwd"))
	assert.Equal(t, accessToken, credentials.Credentials().AccessToken)

	token, err := authenticator.AccessToken()
	require.NoError(t, err)
	assert.Equal(t, accessToken, token)
}

func TestAccessToken(t *testing.T) {
	t.Parallel()

	freshAccessToken := jwtWithExpiry(time.Now().Add(time.Hour))
	freshRefreshToken := jwtWithExpiry(time.Now().Add(24 * time.Hour))

	testCases := []struct {
		name          string
		credentials   config.Credentials
		refreshError  error
		errorContains string
		expectedToken string
	}{
		{
			name:          "should return error when credentials are empty",
			errorContains: "not logged in",
		},
		{
			name: "should return access token when it isn't expired",
			credentials: config.Credentials{
				AccessToken:           "valid access token",
				RefreshToken:          freshRefreshToken,
				AccessTokenExpiresAt:  time.Now().Add(time.Hour),
				RefreshTokenExpiresAt: time.Now().Add(2 * time.Hour),
			},
			expectedToken: "valid access token",
		},
		{
			name: "should return error when token refresh fails",
			credentials: config.Credentials{
				AccessToken:           "expired access token",
				RefreshToken:          freshRefreshToken,
				AccessTokenExpiresAt:  time.Now().Add(-time.Hour),
				RefreshTokenExpiresAt: time.Now().Add(time.Hour),
			},
			refreshError:  errors.New("failed to perform token refresh api call"),
			errorContains: "failed to perform token refresh api call",
		},
		{
			name: "should save refreshed token when all validations passed",
			credentials: config.Credentials{
				AccessToken:           "old access token",
				RefreshToken:          freshRefreshToken,
				AccessTokenExpiresAt:  time.Now().Add(-time.Hour),
				RefreshTokenExpiresAt: time.Now().Add(time.Hour),
			},
			expectedToken: freshAccessToken,
		},
	}

	for _, v := range testCases {
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()

			credentials := newCredentialsStore(t, v.credentials)
			notifier := fakes.NewNotifier(t)

			httpClient := mockapi.NewHTTPClient(t)
			if !v.credentials.Empty() && v.credentials.AccessTokenExpired() {
				httpClient.On("RefreshToken", v.credentials.AccessToken, v.credentials.RefreshToken).
					Return(&model.Credentials{AccessToken: freshAccessToken, RefreshToken: freshRefreshToken}, v.refreshError)
			}

			authenticator := newAuthenticator(t, httpClient, credentials, notifier, 0)

			token, err := authenticator.AccessToken()

			if v.errorContains != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), v.errorContains)
			} else {
				require.NoError(t, err)
				assert.Equal(t, v.expectedToken, token)
				assert.Equal(t, v.expectedToken, credentials.Credentials().AccessToken)
			}

			assert.True(t, notifier.NoEventsReceived())
		})
	}
}

func TestLogout(t *testing.T) {
	t.Parallel()

	saveError := errors.New("error")

	testCases := []struct {
		name      string
		saveError error
	}{
		{
			name:      "should return error if reset fails",
			saveError: saveError,
		},
		{
			name: "credentials should be empty",
		},
	}

	for _, v := range testCases {
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()

			credentials := config.Credentials{AccessToken: "token", RefreshToken: "refresh token"}

			storage := mockedstorage.NewStorage[*config.Credentials](t)
			storage.On("Model").Return(&credentials).Maybe()
			storage.On("Reset").Return(v.saveError)

			authenticator := newAuthenticator(t, nil, config.NewCredentialsStoreWithStorage(storage), nil, 0)

			assert.Equal(t, v.saveError, authenticator.Logout())
		})
	}
}

// TestUnauthorizedDoesNotImmediatelyLogout asserts that a single (or short burst of) 401
// from /refresh_token does NOT clear local credentials. The authenticator must keep
// retrying (gated by backoff) until the unauthorized grace has elapsed; only then is the
// app logout triggered. Regression coverage for the bug where one 401 logged the user out.
func TestUnauthorizedDoesNotImmediatelyLogout(t *testing.T) {
	t.Parallel()

	const grace = 300 * time.Millisecond

	credentials := newCredentialsStore(t, config.Credentials{
		AccessToken:           "expired access token",
		RefreshToken:          jwtWithExpiry(time.Now().Add(7 * 24 * time.Hour)),
		AccessTokenExpiresAt:  time.Now().Add(-time.Minute),
		RefreshTokenExpiresAt: time.Now().Add(7 * 24 * time.Hour),
	})

	notifier := fakes.NewNotifier(t)

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("RefreshToken", "expired access token", credentials.Credentials().RefreshToken).
		Return(nil, fmt.Errorf("InvalidRefreshToken: %w", httpclient.ErrUnauthorized))

	authenticator := newAuthenticator(t, httpClient, credentials, notifier, grace)

	_, err := authenticator.AccessToken()
	require.Error(t, err)
	assert.False(t, credentials.Credentials().Empty(), "credentials must NOT be cleared on a single 401")
	assert.True(t, notifier.NoEventsReceived(), "no offline notification should fire below the threshold")

	time.Sleep(grace)

	_, err = authenticator.AccessToken()
	require.Error(t, err)
	assert.True(t, credentials.Credentials().Empty(), "credentials must be cleared once the grace elapsed")
	// Published on its own goroutine so a blocked broker cannot hold the authenticator lock.
	assert.Eventually(t, func() bool {
		return notifier.IsEventReceived("easee_status_offline")
	}, 2*time.Second, 10*time.Millisecond)
}

// TestExpiredRefreshTokenLogsOut asserts a refresh token past its local expiry logs the app
// out without even calling the API.
func TestExpiredRefreshTokenLogsOut(t *testing.T) {
	t.Parallel()

	credentials := newCredentialsStore(t, config.Credentials{
		AccessToken:           "expired access token",
		RefreshToken:          "expired refresh token",
		AccessTokenExpiresAt:  time.Now().Add(-time.Hour),
		RefreshTokenExpiresAt: time.Now().Add(-time.Minute),
	})

	notifier := fakes.NewNotifier(t)

	authenticator := newAuthenticator(t, mockapi.NewHTTPClient(t), credentials, notifier, time.Hour)

	_, err := authenticator.AccessToken()
	require.Error(t, err)
	assert.True(t, credentials.Credentials().Empty())
	// Published on its own goroutine so a blocked broker cannot hold the authenticator lock.
	assert.Eventually(t, func() bool {
		return notifier.IsEventReceived("easee_status_offline")
	}, 2*time.Second, 10*time.Millisecond)
}

// TestRefreshUsesOneSessionForBothTokens asserts that a login landing between the framework's
// credentials snapshot and the exchange request cannot pair the new session's access token with
// the old session's refresh token - Easee rejects such a pair, and the 401 would be charged to
// a session that never made the request.
func TestRefreshUsesOneSessionForBothTokens(t *testing.T) {
	t.Parallel()

	refreshing := config.Credentials{
		AccessToken:           "session A access token",
		RefreshToken:          jwtWithExpiry(time.Now().Add(24 * time.Hour)),
		AccessTokenExpiresAt:  time.Now().Add(-time.Hour),
		RefreshTokenExpiresAt: time.Now().Add(24 * time.Hour),
	}

	loggedIn := config.Credentials{
		AccessToken:           "session B access token",
		RefreshToken:          jwtWithExpiry(time.Now().Add(48 * time.Hour)),
		AccessTokenExpiresAt:  time.Now().Add(time.Hour),
		RefreshTokenExpiresAt: time.Now().Add(48 * time.Hour),
	}

	credentials := &loginDuringRefreshStore{
		CredentialsStore: newCredentialsStore(t, refreshing),
		loginWith:        &loggedIn,
	}

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("RefreshToken", refreshing.AccessToken, refreshing.RefreshToken).
		Return(&model.Credentials{
			AccessToken:  jwtWithExpiry(time.Now().Add(time.Hour)),
			RefreshToken: jwtWithExpiry(time.Now().Add(24 * time.Hour)),
		}, nil)

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), time.Hour)

	_, err := authenticator.AccessToken()
	require.NoError(t, err)

	assert.Equal(t, loggedIn, credentials.Credentials(), "the refresh must not write over the session that replaced it")
}

// loginDuringRefreshStore replaces the stored session right after the framework has read it,
// which is the window a concurrent Login occupies.
type loginDuringRefreshStore struct {
	*config.CredentialsStore

	loginWith *config.Credentials
}

func (s *loginDuringRefreshStore) Credentials() config.Credentials {
	credentials := s.CredentialsStore.Credentials()

	if s.loginWith != nil {
		login := *s.loginWith
		s.loginWith = nil

		_ = s.SetCredentials(login)
	}

	return credentials
}

// TestRefreshBackoff asserts that repeated failures suspend further refresh attempts and that
// the suspension is reported as ErrRefreshBackoff, which callers downgrade to a debug log.
func TestRefreshBackoff(t *testing.T) {
	t.Parallel()

	credentials := newCredentialsStore(t, config.Credentials{
		AccessToken:           "expired access token",
		RefreshToken:          jwtWithExpiry(time.Now().Add(24 * time.Hour)),
		AccessTokenExpiresAt:  time.Now().Add(-time.Hour),
		RefreshTokenExpiresAt: time.Now().Add(24 * time.Hour),
	})

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("RefreshToken", "expired access token", credentials.Credentials().RefreshToken).
		Return(nil, errors.New("failed to perform token refresh api call"))

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), 0)

	_, err := authenticator.AccessToken()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to perform token refresh api call")

	_, err = authenticator.AccessToken()
	require.ErrorIs(t, err, api.ErrRefreshBackoff)
}

func newAuthenticator(
	t *testing.T,
	httpClient api.HTTPClient,
	credentials api.CredentialsStore,
	notifier api.Notifier,
	grace time.Duration,
) api.Authenticator {
	t.Helper()

	cfg := &config.Config{}
	storage := mockedstorage.NewStorage[*config.Config](t)
	storage.On("Model").Return(cfg).Maybe()
	storage.On("Save").Return(nil).Maybe()

	cfgSrv := config.NewService(storage)
	require.NoError(t, cfgSrv.SetAuthenticatorBackoff(time.Hour, time.Hour, time.Hour, 1, 1, grace))

	mqtt := fimpgo.NewMqttTransport("", "", "", "", true, 1, 1, nil)

	return api.NewAuthenticator(httpClient, credentials, cfgSrv, lifecycle.New(nil), notifier, mqtt, fimptype.EaseeService, nil)
}

func newCredentialsStore(t *testing.T, credentials config.Credentials) *config.CredentialsStore {
	t.Helper()

	return config.NewCredentialsStoreWithStorage(
		fakes.NewConfigStorage(t, &credentials, func() *config.Credentials { return &config.Credentials{} }),
	)
}

// jwtWithExpiry builds an unsigned JWT carrying only an expiry claim.
func jwtWithExpiry(expiresAt time.Time) string {
	encode := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

	return encode(`{"alg":"none"}`) + "." + encode(fmt.Sprintf(`{"exp":%d}`, expiresAt.Unix())) + "."
}

// TestRefreshPairsTokensOfTheRotationItExchanges covers a rotation the store refused to persist:
// the framework keeps it in memory and exchanges its refresh token on the next attempt, so the
// access token has to come from that same rotation. Reading it off the store instead pairs two
// sessions, which Easee rejects.
func TestRefreshPairsTokensOfTheRotationItExchanges(t *testing.T) {
	t.Parallel()

	stored := config.Credentials{
		AccessToken:           "stored access token",
		RefreshToken:          jwtWithExpiry(time.Now().Add(24 * time.Hour)),
		AccessTokenExpiresAt:  time.Now().Add(-time.Hour),
		RefreshTokenExpiresAt: time.Now().Add(24 * time.Hour),
	}

	rotated := &model.Credentials{
		AccessToken:  "rotated access token",
		RefreshToken: jwtWithExpiry(time.Now().Add(48 * time.Hour)),
	}

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("RefreshToken", stored.AccessToken, stored.RefreshToken).Return(rotated, nil).Once()
	httpClient.On("RefreshToken", rotated.AccessToken, rotated.RefreshToken).
		Return(&model.Credentials{AccessToken: "final access token", RefreshToken: rotated.RefreshToken}, nil).Once()

	credentials := &refusingStore{CredentialsStore: newCredentialsStore(t, stored)}
	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), time.Hour)

	token, err := authenticator.AccessToken()
	require.NoError(t, err)
	assert.Equal(t, rotated.AccessToken, token)

	// The rotation was never persisted and carries no expiry, so the next call refreshes again -
	// this time off the in-memory rotation rather than off the store.
	token, err = authenticator.AccessToken()
	require.NoError(t, err)
	assert.Equal(t, "final access token", token)
}

// refusingStore rejects every write, which is what leaves the framework holding a rotation it
// could not persist.
type refusingStore struct {
	*config.CredentialsStore
}

func (s *refusingStore) RefreshCredentials(config.Credentials, string) error {
	return errors.New("storage is read-only")
}

func sessionWithPassword(accessExpiresAt, refreshExpiresAt time.Time) config.Credentials {
	return config.Credentials{
		AccessToken:           "old access token",
		RefreshToken:          jwtWithExpiry(refreshExpiresAt),
		AccessTokenExpiresAt:  accessExpiresAt,
		RefreshTokenExpiresAt: refreshExpiresAt,
		Username:              "user",
		Password:              "pwd",
	}
}

func newSession() *model.Credentials {
	return &model.Credentials{
		AccessToken:  jwtWithExpiry(time.Now().Add(24 * time.Hour)),
		RefreshToken: jwtWithExpiry(time.Now().Add(60 * 24 * time.Hour)),
	}
}

func TestReloginWhenTheSessionEnded(t *testing.T) {
	t.Parallel()

	credentials := newCredentialsStore(t, sessionWithPassword(time.Now().Add(-time.Minute), time.Now().Add(-time.Minute)))
	notifier := fakes.NewNotifier(t)
	session := newSession()

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("Login", "user", "pwd").Return(session, nil).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, notifier, time.Hour)

	token, err := authenticator.AccessToken()
	require.NoError(t, err)

	assert.Equal(t, session.AccessToken, token)
	assert.Equal(t, session.RefreshToken, credentials.Credentials().RefreshToken)
	assert.Equal(t, config.Secret("user"), credentials.Credentials().Username)
	assert.Equal(t, config.Secret("pwd"), credentials.Credentials().Password)
	assert.True(t, notifier.NoEventsReceived())
}

func TestReloginInsteadOfRefreshInTheSessionsLastHours(t *testing.T) {
	hook := logtest.NewLocal(log.StandardLogger())
	endsAt := time.Now().Add(90 * time.Minute)
	credentials := newCredentialsStore(t, sessionWithPassword(time.Now().Add(2*time.Minute), endsAt))
	session := newSession()

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("Login", "user", "pwd").Return(session, nil).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), time.Hour)

	token, err := authenticator.AccessToken()
	require.NoError(t, err)
	assert.Equal(t, session.AccessToken, token)
	assert.Contains(t, infoMessages(hook), "[auth] Log in again with the stored password: session ends at "+endsAt.Format(time.RFC3339))
}

// Easee's access token lives an hour, so a session with hours left is refreshed: a password login at every
// exchange is what issue 65 found in the field.
func TestRefreshWhileTheSessionHasHoursLeft(t *testing.T) {
	t.Parallel()

	credentials := newCredentialsStore(t, sessionWithPassword(time.Now().Add(-time.Minute), time.Now().Add(20*time.Hour)))
	session := newSession()

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("RefreshToken", "old access token", credentials.Credentials().RefreshToken).Return(session, nil).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), time.Hour)

	token, err := authenticator.AccessToken()
	require.NoError(t, err)
	assert.Equal(t, session.AccessToken, token)
}

// The session still has up to two hours left, so a login failing for a reason other than the password
// must not cost it.
func TestFailedReloginInTheSessionsLastHoursFallsBackToRefresh(t *testing.T) {
	t.Parallel()

	credentials := newCredentialsStore(t, sessionWithPassword(time.Now().Add(-time.Minute), time.Now().Add(90*time.Minute)))
	session := newSession()

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("Login", "user", "pwd").Return(nil, errors.New("login request failed, status code: 500")).Once()
	httpClient.On("RefreshToken", "old access token", credentials.Credentials().RefreshToken).Return(session, nil).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), time.Hour)

	token, err := authenticator.AccessToken()
	require.NoError(t, err)
	assert.Equal(t, session.AccessToken, token)
	assert.Equal(t, config.Secret("pwd"), credentials.Credentials().Password)
}

// A changed password ends the session when the refresh token does, not up to two hours early.
func TestRejectedPasswordInTheSessionsLastHoursFallsBackToRefresh(t *testing.T) {
	t.Parallel()

	credentials := newCredentialsStore(t, sessionWithPassword(time.Now().Add(-time.Minute), time.Now().Add(90*time.Minute)))
	session := newSession()

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("Login", "user", "pwd").
		Return(nil, fmt.Errorf("login request failed, status code: 400: %w", api.ErrInvalidCredentials)).Once()
	httpClient.On("RefreshToken", "old access token", credentials.Credentials().RefreshToken).Return(session, nil).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), time.Hour)

	token, err := authenticator.AccessToken()
	require.NoError(t, err)
	assert.Equal(t, session.AccessToken, token)
	assert.Empty(t, credentials.Credentials().Password)
}

// A rejected refresh after the failed login reports that login's failure: the outage stays transient
// instead of counting as an unauthorized exchange, without a second login in the same exchange.
func TestFailedReloginThenRejectedRefreshStaysTransient(t *testing.T) {
	t.Parallel()

	credentials := newCredentialsStore(t, sessionWithPassword(time.Now().Add(-time.Minute), time.Now().Add(90*time.Minute)))

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("Login", "user", "pwd").Return(nil, errors.New("login request failed, status code: 500")).Once()
	httpClient.On("RefreshToken", "old access token", credentials.Credentials().RefreshToken).
		Return(nil, fmt.Errorf("InvalidRefreshToken: %w", httpclient.ErrUnauthorized)).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), 0)

	_, err := authenticator.AccessToken()
	require.Error(t, err)
	assert.NotErrorIs(t, err, auth.ErrReloginRequired)
	assert.NotEmpty(t, credentials.Credentials().RefreshToken)
	assert.Equal(t, config.Secret("pwd"), credentials.Credentials().Password)
}

func TestRejectedPasswordThenFailedRefreshKeepsTheSession(t *testing.T) {
	t.Parallel()

	credentials := newCredentialsStore(t, sessionWithPassword(time.Now().Add(-time.Minute), time.Now().Add(90*time.Minute)))

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("Login", "user", "pwd").
		Return(nil, fmt.Errorf("login request failed, status code: 400: %w", api.ErrInvalidCredentials)).Once()
	httpClient.On("RefreshToken", "old access token", credentials.Credentials().RefreshToken).
		Return(nil, errors.New("refresh request failed, status code: 503")).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), 0)

	_, err := authenticator.AccessToken()
	require.Error(t, err)
	assert.NotErrorIs(t, err, auth.ErrReloginRequired)
	assert.NotEmpty(t, credentials.Credentials().RefreshToken)
	assert.Empty(t, credentials.Credentials().Password)
}

func TestReloginWhenRefreshIsRejected(t *testing.T) {
	hook := logtest.NewLocal(log.StandardLogger())
	credentials := newCredentialsStore(t, sessionWithPassword(time.Now().Add(-time.Minute), time.Now().Add(7*24*time.Hour)))
	session := newSession()

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("RefreshToken", "old access token", credentials.Credentials().RefreshToken).
		Return(nil, fmt.Errorf("InvalidRefreshToken: %w", httpclient.ErrUnauthorized)).Once()
	httpClient.On("Login", "user", "pwd").Return(session, nil).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), time.Hour)

	token, err := authenticator.AccessToken()
	require.NoError(t, err)
	assert.Equal(t, session.AccessToken, token)
	assert.Contains(t, infoMessages(hook), "[auth] Log in again with the stored password: refresh rejected")
}

// infoMessages reads a hook on the global logger, so its tests do not run in parallel: other tests log re-logins too.
func infoMessages(hook *logtest.Hook) []string {
	var messages []string

	for _, entry := range hook.AllEntries() {
		if entry.Level == log.InfoLevel {
			messages = append(messages, entry.Message)
		}
	}

	return messages
}

// Easee locks the account for about an hour after repeated failed logins, which would then
// refuse the user's own valid login too, so a rejected password is tried exactly once.
func TestRejectedPasswordIsForgottenAfterOneAttempt(t *testing.T) {
	t.Parallel()

	credentials := newCredentialsStore(t, sessionWithPassword(time.Now().Add(-time.Minute), time.Now().Add(-time.Minute)))

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("Login", "user", "pwd").
		Return(nil, fmt.Errorf("login request failed, status code: 400: %w", api.ErrInvalidCredentials)).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), time.Hour)

	_, err := authenticator.AccessToken()
	require.Error(t, err)
	assert.Empty(t, credentials.Credentials().Password)

	_, err = authenticator.AccessToken()
	require.ErrorIs(t, err, auth.ErrReloginRequired)
	assert.True(t, credentials.Credentials().Empty())
}

func TestFailedReloginKeepsThePassword(t *testing.T) {
	t.Parallel()

	credentials := newCredentialsStore(t, sessionWithPassword(time.Now().Add(-time.Minute), time.Now().Add(-time.Minute)))

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("Login", "user", "pwd").
		Return(nil, errors.New("login request failed, status code: 500")).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), time.Hour)

	_, err := authenticator.AccessToken()
	require.Error(t, err)
	assert.Equal(t, config.Secret("pwd"), credentials.Credentials().Password)
}

func TestReloginDoesNotReplaceASessionThatLandedMeanwhile(t *testing.T) {
	t.Parallel()

	loggedIn := config.Credentials{
		AccessToken:           "session B access token",
		RefreshToken:          jwtWithExpiry(time.Now().Add(48 * time.Hour)),
		AccessTokenExpiresAt:  time.Now().Add(time.Hour),
		RefreshTokenExpiresAt: time.Now().Add(48 * time.Hour),
		Username:              "other",
		Password:              "other-pwd",
	}

	credentials := &loginDuringRefreshStore{
		CredentialsStore: newCredentialsStore(t, sessionWithPassword(time.Now().Add(-time.Minute), time.Now().Add(-time.Minute))),
		loginWith:        &loggedIn,
	}

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("Login", "user", "pwd").Return(newSession(), nil).Once()

	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), time.Hour)

	_, err := authenticator.AccessToken()
	require.NoError(t, err)

	assert.Equal(t, loggedIn, credentials.Credentials())
}

func TestRejectedPasswordIsForgottenAfterAnUnsavedRotationPersists(t *testing.T) {
	t.Parallel()

	stored := sessionWithPassword(time.Now().Add(-time.Minute), time.Now().Add(7*24*time.Hour))
	rotatedRefreshToken := jwtWithExpiry(time.Now().Add(8 * 24 * time.Hour))

	httpClient := mockapi.NewHTTPClient(t)
	httpClient.On("RefreshToken", stored.AccessToken, stored.RefreshToken).
		Return(&model.Credentials{AccessToken: "rotated access token", RefreshToken: rotatedRefreshToken}, nil).Once()
	httpClient.On("RefreshToken", "rotated access token", rotatedRefreshToken).
		Return(nil, fmt.Errorf("InvalidRefreshToken: %w", httpclient.ErrUnauthorized)).Once()
	httpClient.On("Login", "user", "pwd").
		Return(nil, fmt.Errorf("login request failed, status code: 400: %w", api.ErrInvalidCredentials)).Once()

	credentials := &refuseOnceStore{CredentialsStore: newCredentialsStore(t, stored)}
	authenticator := newAuthenticator(t, httpClient, credentials, fakes.NewNotifier(t), time.Hour)

	_, err := authenticator.AccessToken()
	require.NoError(t, err)

	_, err = authenticator.AccessToken()
	require.Error(t, err)
	assert.Equal(t, rotatedRefreshToken, credentials.Credentials().RefreshToken)
	assert.Empty(t, credentials.Credentials().Password)
}

type refuseOnceStore struct {
	*config.CredentialsStore

	refused bool
}

func (s *refuseOnceStore) RefreshCredentials(credentials config.Credentials, expected string) error {
	if !s.refused {
		s.refused = true

		return errors.New("storage is read-only")
	}

	return s.CredentialsStore.RefreshCredentials(credentials, expected)
}
