package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/futurehomeno/cliffhanger/auth"
	"github.com/futurehomeno/cliffhanger/httpclient"
	"github.com/futurehomeno/cliffhanger/router"
	"github.com/futurehomeno/fimpgo/fimptype"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"

	"github.com/futurehomeno/edge-easee-adapter/internal/model"
)

var (
	// ErrNotLoggedIn is returned when no credentials are stored locally so callers can downgrade their logging.
	ErrNotLoggedIn = auth.ErrNotLoggedIn
	// ErrRefreshBackoff is returned while the authenticator is in backoff after refresh-token failures, to avoid hammering the API.
	ErrRefreshBackoff = errors.New("too many requests: backoff")
	// ErrEmptyCredentials is returned when a login is attempted without a username or password,
	// so the request is never spent against Easee's per-account failed-login lockout.
	ErrEmptyCredentials = errors.New("username and password must not be empty")
	// ErrInvalidCredentials marks a login Easee refused for the username or password.
	ErrInvalidCredentials = errors.New("invalid credentials")
)

const (
	loginURI        = "/api/accounts/login"
	tokenRefreshURI = "/api/accounts/refresh_token" //nolint:gosec
	chargersURI     = "/api/chargers"
	profileURI      = "/api/accounts/profile"

	chargerConfigURITemplate   = "/api/chargers/%s/config"
	chargerSiteURITemplate     = "/api/chargers/%s/site"
	chargerSettingsURITemplate = "/api/chargers/%s/settings"
	dynamicCurrentURITemplate  = "/api/chargers/%s/commands/set_dynamic_charger_current"
	chargerStopURITemplate     = "/api/chargers/%s/commands/pause_charging"
	cableLockURITemplate       = "/api/chargers/%s/commands/lock_state"
	phaseModeURITemplate       = "/api/chargers/%s/commands/set_phase_mode"
	chargerDetailsURITemplate  = "/api/chargers/%s/details?alwaysGetChargerAccessLevel=false"

	authorizationHeader = "Authorization"
	contentTypeHeader   = "Content-Type"

	jsonContentType = "application/*+json"
)

type HTTPClient interface {
	UpdateMaxCurrent(accessToken, chargerID string, current float64) error
	// UpdateDynamicCurrent sets the dynamic current, which Easee uses as the offered current.
	UpdateDynamicCurrent(accessToken, chargerID string, current float64) error
	Login(userName, password string) (*model.Credentials, error)
	// RefreshToken exchanges an access/refresh token pair for a new one.
	RefreshToken(accessToken, refreshToken string) (*model.Credentials, error)
	StopCharging(accessToken, chargerID string) error
	ChargerConfig(accessToken, chargerID string) (*model.ChargerConfig, error)
	// ChargerSiteInfo retrieves the rated current, used as the supported max current.
	ChargerSiteInfo(accessToken, chargerID string) (*model.ChargerSiteInfo, error)
	Chargers(accessToken string) ([]model.Charger, error)
	// ChargerDetails carries the product name.
	ChargerDetails(accessToken string, chargerID string) (model.ChargerDetails, error)
	SetCableAlwaysLocked(accessToken string, chargerID string, locked bool) error
	SetPhaseMode(accessToken string, chargerID string, phaseMode int) error
	Ping(accessToken string) error
}

var idSegment = regexp.MustCompile(`[^/]*\d[^/]*`)

type httpClient struct {
	httpClient *http.Client
	baseURL    string
	deprecated sync.Map
}

func NewHTTPClient(http *http.Client, baseURL string) HTTPClient {
	return &httpClient{
		httpClient: http,
		baseURL:    baseURL,
	}
}

func (c *httpClient) Login(userName, password string) (*model.Credentials, error) {
	body := loginBody{
		Username: strings.TrimSpace(userName),
		Password: strings.TrimSpace(password),
	}

	req, err := httpclient.NewJSONRequest(context.Background(), http.MethodPost, c.baseURL+loginURI, body,
		map[string]string{contentTypeHeader: jsonContentType})
	if err != nil {
		return nil, errors.Wrap(err, "failed to create login request")
	}

	resp, err := c.do(req)
	if err != nil {
		return nil, transportError(err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		err = c.handleFailedResponse(resp, "login request failed: unexpected status code")
		if resp.StatusCode == http.StatusBadRequest || errors.Is(err, httpclient.ErrUnauthorized) {
			err = fmt.Errorf("%w: %w", ErrInvalidCredentials, err)
		}

		return nil, err
	}

	credentials := &model.Credentials{}

	err = c.readResponseBody(resp, credentials)
	if err != nil {
		return nil, errors.Wrap(err, "could not read response body")
	}

	if credentials.AccessToken == "" {
		return nil, errors.New("login response carries no access token")
	}

	logTokenLifetime(credentials)

	return credentials, nil
}

func (c *httpClient) RefreshToken(accessToken, refreshToken string) (*model.Credentials, error) {
	body := refreshBody{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
	}

	req, err := httpclient.NewJSONRequest(context.Background(), http.MethodPost, c.baseURL+tokenRefreshURI, body,
		map[string]string{contentTypeHeader: jsonContentType})
	if err != nil {
		return nil, errors.Wrap(err, "failed to create token refresh request")
	}

	resp, err := c.do(req)
	if err != nil {
		return nil, transportError(err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, c.handleFailedResponse(resp, "token refresh request failed")
	}

	loginData := &model.Credentials{}

	if err = c.readResponseBody(resp, loginData); err != nil {
		return nil, errors.Wrap(err, "could not read token refresh response body")
	}

	if loginData.AccessToken == "" {
		return nil, errors.New("token refresh response carries no access token")
	}

	logTokenLifetime(loginData)

	return loginData, nil
}

func logTokenLifetime(credentials *model.Credentials) {
	log.Infof("[auth] Access token expiresIn=%ds expiresAt=%s refreshExpiresAt=%s",
		credentials.ExpiresIn, accessTokenExpiry(credentials).Local().Format(time.RFC3339),
		tokenExpiration(credentials.RefreshToken, time.Time{}).Local().Format(time.RFC3339))
}

func (c *httpClient) UpdateMaxCurrent(accessToken, chargerID string, current float64) error {
	return c.postCommand(accessToken, c.buildURL(chargerSettingsURITemplate, chargerID),
		maxCurrentBody{MaxChargerCurrent: current}, "update max current request")
}

func (c *httpClient) UpdateDynamicCurrent(accessToken, chargerID string, current float64) error {
	// Minutes 0 keeps the limit until the next write, a reboot or an unplug. Documented to answer 200.
	return c.postCommand(accessToken, c.buildURL(dynamicCurrentURITemplate, chargerID),
		dynamicCurrentBody{Amps: int(current)}, "update dynamic current request", http.StatusOK, http.StatusAccepted)
}

func (c *httpClient) StopCharging(accessToken, chargerID string) error {
	return c.postCommand(accessToken, c.buildURL(chargerStopURITemplate, chargerID), nil, "stop charging request")
}

func (c *httpClient) SetCableAlwaysLocked(accessToken, chargerID string, locked bool) error {
	return c.postCommand(accessToken, c.buildURL(cableLockURITemplate, chargerID),
		cableLockStateBody{State: locked}, "cable lock request", http.StatusOK, http.StatusAccepted)
}

func (c *httpClient) SetPhaseMode(accessToken, chargerID string, phaseMode int) error {
	// Documented to answer 200, but Easee has been observed answering 202 as well.
	return c.postCommand(accessToken, c.buildURL(phaseModeURITemplate, chargerID),
		phaseModeBody{PhaseMode: phaseMode}, "phase mode request", http.StatusOK, http.StatusAccepted)
}

func (c *httpClient) ChargerConfig(accessToken, chargerID string) (*model.ChargerConfig, error) {
	var chargerConfig model.ChargerConfig
	if err := c.getResponse(&chargerConfig, c.buildURL(chargerConfigURITemplate, chargerID), accessToken); err != nil {
		return nil, err
	}

	return &chargerConfig, nil
}

func (c *httpClient) ChargerSiteInfo(accessToken, chargerID string) (*model.ChargerSiteInfo, error) {
	var siteInfo model.ChargerSiteInfo
	if err := c.getResponse(&siteInfo, c.buildURL(chargerSiteURITemplate, chargerID), accessToken); err != nil {
		return nil, err
	}

	return &siteInfo, nil
}

func (c *httpClient) Chargers(accessToken string) ([]model.Charger, error) {
	var chargers []model.Charger
	if err := c.getResponse(&chargers, c.baseURL+chargersURI, accessToken); err != nil {
		return nil, err
	}

	return chargers, nil
}

func (c *httpClient) ChargerDetails(accessToken string, chargerID string) (model.ChargerDetails, error) {
	var details model.ChargerDetails
	if err := c.getResponse(&details, c.buildURL(chargerDetailsURITemplate, chargerID), accessToken); err != nil {
		return model.ChargerDetails{}, err
	}

	return details, nil
}

func (c *httpClient) Ping(accessToken string) error {
	return c.getResponse(&struct{}{}, c.baseURL+profileURI, accessToken)
}

func (c *httpClient) do(req *http.Request) (*http.Response, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil || resp.Header.Get("Deprecation") == "" && resp.Header.Get("Sunset") == "" {
		return resp, err
	}

	endpoint := resp.Request.Method + " " + idSegment.ReplaceAllString(resp.Request.URL.Path, "{id}")
	if _, warned := c.deprecated.LoadOrStore(endpoint, true); !warned {
		log.Warnf("[api] Easee flags %s deprecated: Deprecation=%s Sunset=%s Link=%s", endpoint,
			resp.Header.Get("Deprecation"), resp.Header.Get("Sunset"), strings.Join(resp.Header.Values("Link"), ", "))
	}

	return resp, nil
}

func (c *httpClient) buildURL(path string, args ...any) string {
	return c.baseURL + fmt.Sprintf(path, args...)
}

func transportError(err error) error {
	return router.NewError(fimptype.ErrorCodeUnavailable, "Easee cloud cannot be reached", fmt.Errorf("transport error: %w", err))
}

// handleFailedResponse carries the URL and response body in the cause, which only the log shows.
func (c *httpClient) handleFailedResponse(resp *http.Response, message string) error {
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1024))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	cause := fmt.Errorf("%s %s: %s, status code: %d, body: %q", resp.Request.Method, resp.Request.URL, message, resp.StatusCode, body)

	if readErr != nil {
		cause = fmt.Errorf("%w (body read: %w)", cause, readErr)
	}

	// ErrorFromResponse is nil below 300, and the command endpoints treat anything but 202 as a
	// failure - Easee answers some of them 200. Wrapping nil renders as %!w(<nil>).
	if err := httpclient.ErrorFromResponse(resp); err != nil {
		cause = fmt.Errorf("%w: %w", cause, err)
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return router.NewError(fimptype.ErrorCodeUnauthorized, "Easee refused the credentials", cause)
	case resp.StatusCode == http.StatusNotFound:
		return router.NewError(fimptype.ErrorCodeNotFound, "Easee does not know the charger", cause)
	case resp.StatusCode == http.StatusTooManyRequests:
		return router.NewError(fimptype.ErrorCodeRateLimited, "the Easee cloud limits requests for now", cause)
	case resp.StatusCode >= http.StatusInternalServerError:
		return router.NewError(fimptype.ErrorCodeUnavailable, "Easee cloud is not available", cause)
	default:
		return router.NewError(fimptype.ErrorCodeDeviceRefused, "Easee refused the request", cause)
	}
}

func (c *httpClient) readResponseBody(r *http.Response, body any) error {
	err := json.NewDecoder(r.Body).Decode(body)
	if err != nil {
		return errors.Wrap(err, "could not decode response body")
	}

	return nil
}

func (c *httpClient) bearerTokenHeader(authToken string) string {
	return "Bearer " + authToken
}

// postCommand sends a command to the Easee cloud and checks the status against okStatuses,
// defaulting to 202 - the answer the command endpoints are documented to give.
// A nil body sends no content type, as the endpoints taking no body reject one.
func (c *httpClient) postCommand(accessToken, url string, body any, message string, okStatuses ...int) error {
	headers := map[string]string{authorizationHeader: c.bearerTokenHeader(accessToken)}
	if body != nil {
		headers[contentTypeHeader] = jsonContentType
	}

	req, err := httpclient.NewJSONRequest(context.Background(), http.MethodPost, url, body, headers)
	if err != nil {
		return errors.Wrap(err, "failed to create "+message)
	}

	resp, err := c.do(req)
	if err != nil {
		return transportError(err)
	}

	defer func() { _ = resp.Body.Close() }()

	if len(okStatuses) == 0 {
		okStatuses = []int{http.StatusAccepted}
	}

	if !slices.Contains(okStatuses, resp.StatusCode) {
		return c.handleFailedResponse(resp, message+" failed: unexpected status code")
	}

	return nil
}

func (c *httpClient) getResponse(state any, url, accessToken string) error {
	req, err := httpclient.NewJSONRequest(context.Background(), http.MethodGet, url, nil,
		map[string]string{authorizationHeader: c.bearerTokenHeader(accessToken)})
	if err != nil {
		return errors.Wrap(err, "failed to create request")
	}

	resp, err := c.do(req)
	if err != nil {
		return transportError(err)
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.WithError(err).Error("failed to close response body")
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return c.handleFailedResponse(resp, "unexpected status code")
	}

	if err = c.readResponseBody(resp, state); err != nil {
		return errors.Wrap(err, "could not read response body")
	}

	return nil
}
