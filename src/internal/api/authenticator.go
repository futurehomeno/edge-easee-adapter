package api

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/futurehomeno/cliffhanger/auth"
	"github.com/futurehomeno/cliffhanger/backoff"
	"github.com/futurehomeno/cliffhanger/httpclient"
	"github.com/futurehomeno/cliffhanger/lifecycle"
	"github.com/futurehomeno/cliffhanger/notification"
	"github.com/futurehomeno/fimpgo"
	"github.com/futurehomeno/fimpgo/fimptype"
	log "github.com/sirupsen/logrus"

	"github.com/futurehomeno/edge-easee-adapter/internal/config"
	"github.com/futurehomeno/edge-easee-adapter/internal/model"
)

const (
	notificationEaseeStatusOffline = "easee_status_offline"

	logoutAddress = "pt:j1/mt:cmd/rt:ad/rn:easee/ad:1"

	// Easee ends a session 60 days after the password login and refreshing never moves that, so
	// this close to the end the stored password starts a new session instead. It must exceed the
	// access token's lifetime (60 min in field logs), so the last refresh before the end falls inside it.
	reloginLead = 25 * time.Hour
)

// publisher narrows fimpgo.MqttTransport to what the auth-loss path calls, so a successful
// publish can be exercised without a broker.
type publisher interface {
	PublishToTopic(topic string, msg *fimpgo.FimpMessage) error
}

type Notifier interface {
	Event(event *notification.Event) error
}

// CredentialsStore persists the Easee tokens.
type CredentialsStore interface {
	Credentials() config.Credentials
	SetCredentials(config.Credentials) error
	RefreshCredentials(config.Credentials, string) error
	ForgetPassword(username, password config.Secret) error
	ClearCredentials() error
}

type Authenticator interface {
	// Login logs in to the Easee API and persists credentials in the credentials store.
	Login(userName, password string) error
	// AccessToken is responsible for providing a valid access token for the Easee API.
	// It will automatically refresh the token if it's expired.
	// Returns an error if the application is not logged in.
	AccessToken() (string, error)
	Logout() error
}

type authenticator struct {
	authenticator *auth.Authenticator
	http          HTTPClient
	creds         CredentialsStore
	backoff       backoff.Stateful
}

func NewAuthenticator(
	http HTTPClient,
	creds CredentialsStore,
	cfgSvc *config.Service,
	lc *lifecycle.Lifecycle,
	notify Notifier,
	mqtt *fimpgo.MqttTransport,
	serviceName fimptype.ServiceNameT,
	logoutFallback func() error,
) Authenticator {
	a := &authenticator{
		http:    http,
		creds:   creds,
		backoff: cfgSvc.AuthenticatorBackoffStateful(),
	}

	adapter := &credentialsAdapter{store: creds}

	a.authenticator = auth.NewAuthenticator(
		adapter,
		&tokenExchanger{http: http, snapshot: adapter},
		auth.AuthenticatorConfig{
			Backoff: a.backoff,
			// Easee has historically returned transient 401s on a still-valid refresh token,
			// so a rejection streak has to outlive the grace before concluding auth loss.
			UnauthorizedGrace: cfgSvc.AuthenticatorMaxUnauthorized(),
			OnAuthLoss:        authLossHandler(lc, notify, mqtt, serviceName, creds.Credentials, logoutFallback),
		},
	)

	return a
}

func (a *authenticator) Login(userName, password string) error {
	// Refuse blank credentials locally rather than spending a request on them: Easee counts
	// failed logins per account and locks it out for roughly an hour, which then rejects the
	// user's own valid logins too. TrimSpace matches what the client sends, so a whitespace-only
	// password is the same empty string to the API.
	if strings.TrimSpace(userName) == "" || strings.TrimSpace(password) == "" {
		return ErrEmptyCredentials
	}

	creds, err := a.http.Login(userName, password)
	if err != nil {
		return err
	}

	// The store keeps the new credentials in memory when the write fails, so the session is
	// usable until the next restart. Failing the login would mark the app not configured and
	// skip the charger setup over a disk error the next successful save repairs.
	session := credentialsFromResponse(creds)
	session.Username, session.Password = config.Secret(userName), config.Secret(password)

	if err = a.creds.SetCredentials(session); err != nil {
		log.Warnf("[auth] Store credentials err: %v", err)
	}

	a.backoff.Reset()

	return nil
}

func (a *authenticator) AccessToken() (string, error) {
	token, err := a.authenticator.AccessToken()
	if err == nil {
		return token, nil
	}

	// Both mean "not now, still trying": report them as backoff so the caller logs them at
	// debug instead of warning on every request for the whole grace window.
	if errors.Is(err, auth.ErrRefreshSuspended) || errors.Is(err, auth.ErrRefreshDeferred) {
		return "", ErrRefreshBackoff
	}

	return token, err
}

func (a *authenticator) Logout() error {
	log.Info("[auth] Clear credentials on explicit logout")

	return a.creds.ClearCredentials()
}

// authLossHandler marks the auth state lost, notifies the user and asks the app to log out. It
// runs under the authenticator lock, so it does its work on a goroutine and returns at once - the
// credentials are already cleared, and everything it does from there is best-effort.
func authLossHandler(
	lc *lifecycle.Lifecycle,
	notify Notifier,
	mqtt publisher,
	serviceName fimptype.ServiceNameT,
	credentials func() config.Credentials,
	logoutFallback func() error,
) func(string) {
	return func(reason string) {
		log.Infof("[auth] Trigger app logout: %s", reason)

		// Snapshotted first, not next to the goroutine that reads it: the framework cleared the
		// credentials immediately before this callback, and Login() writes to the store without
		// taking the lock this callback holds, so a re-login can land while the lifecycle update
		// waits on its lock or a publish blocks on a broker that is down. A snapshot taken after
		// them would capture that fresh session and the fallback would mistake it for the one it
		// is cleaning up.
		before := credentials()

		// cliffhanger emits the auth/logged_out telemetry only on AUTHENTICATED -> LOST; the
		// logout below alone would skip LOST and go straight to NOT_AUTHENTICATED. Set here, not
		// on the goroutine, so a re-login racing it can neither suppress the loss nor be marked
		// lost itself; the lifecycle emit never blocks.
		lc.SetConnAndAuthStateReason(lifecycle.ConnStateDisconnected, lifecycle.AuthStateLost, reason)

		// Published off this callback: fimpgo gives paho a 15s write timeout and Publish blocks
		// on the outbound queue up to that, so two publishes on a saturated or down broker could
		// hold the authenticator lock for ~30s - stalling every AccessToken caller, including the
		// SignalR token callback, the refresh task and every chargepoint command.
		go func() {
			// A re-login can land in the gap between the snapshot above and this goroutine
			// actually running. The routed cmd.auth.logout handler has no way to tell a stale
			// message from a fresh one, so publishing it here would clear the session that
			// replaced the one this callback is cleaning up.
			if credentials() != before {
				log.Debugf("[auth] Skip auth-loss escalation: a new session replaced the one that triggered it")

				return
			}

			if err := notify.Event(&notification.Event{EventName: notificationEaseeStatusOffline}); err != nil {
				log.Errorf("[auth] Send push notification err: %v", err)
			}

			message := fimpgo.NewNullMessage("cmd.auth.logout", serviceName, nil, nil, nil)

			if err := mqtt.PublishToTopic(logoutAddress, message); err != nil {
				log.Errorf("[auth] Publish logout message to addr=%s err: %v", logoutAddress, err)
			}

			if logoutFallback == nil {
				return
			}

			// Runs whether or not the publish succeeded: the routed cmd.auth.logout handler takes
			// a try-lock that discards the loser rather than queueing it, so a concurrent routed
			// command silently drops the command this path just published. Nothing retries it -
			// the credentials are already cleared, so AccessToken reports "not logged in" instead
			// of another auth loss - which would leave the SignalR client connected and the
			// lifecycle claiming a session until the next restart. Every step of the fallback is
			// idempotent, so running it alongside the routed handler is safe.
			//
			// The fallback also closes the SignalR client, which can be blocked on an
			// AccessToken call waiting for the very lock this callback holds. Re-checking the
			// snapshot guards against a fresh login landing in between: without it, the stale
			// fallback would log the new session straight back out.
			if credentials() != before {
				log.Debugf("[auth] Skip local logout: a new session replaced the one that triggered it")

				return
			}

			if err := logoutFallback(); err != nil {
				log.Errorf("[auth] Local logout err: %v", err)
			}
		}()
	}
}

// credentialsAdapter translates between the persisted Easee credentials and the framework model.
type credentialsAdapter struct {
	store CredentialsStore
	// refreshing is the session handed to the framework for the exchange in progress. The
	// framework reads the credentials and writes them back under a single lock, so one copy
	// is enough to tell a refresh that still owns the session from one that does not.
	refreshing config.Credentials
	// rotated is the last session the framework handed back. It keeps a rotation the store
	// refused available for pairing: the framework exchanges such a rotation rather than what
	// the store holds, and the two access tokens differ.
	rotated config.Credentials
}

// sessionFor returns the tokens issued alongside refreshToken. Easee rejects a pair drawn from
// two sessions, so the access token cannot simply be read off the store.
func (c *credentialsAdapter) sessionFor(refreshToken string) config.Credentials {
	if c.rotated.RefreshToken == refreshToken {
		return c.rotated
	}

	return c.refreshing
}

func (c *credentialsAdapter) Credentials() auth.Credentials {
	creds := c.store.Credentials()
	c.refreshing = creds

	// With a password stored the exchange can always start a new session, so the framework must
	// not conclude auth loss from the refresh token's expiry on its own.
	refreshExpiresAt := creds.RefreshTokenExpiresAt
	if creds.Password != "" {
		refreshExpiresAt = time.Time{}
	}

	return auth.Credentials{
		AccessToken:      creds.AccessToken,
		RefreshToken:     creds.RefreshToken,
		ExpiresAt:        creds.AccessTokenExpiresAt,
		RefreshExpiresAt: refreshExpiresAt,
	}
}

// SetCredentials derives both expiry times from the JWTs themselves: Easee rotates the refresh
// token on every exchange and its response carries no refresh expiry, so without this the local
// "refresh token expired" check would go blind after the first refresh.
// It writes through RefreshCredentials with the refresh token the exchange started from, so a
// refresh landing after a logout or a new login cannot bring back the session it belonged to.
func (c *credentialsAdapter) SetCredentials(creds auth.Credentials) error {
	rotated := config.Credentials{
		AccessToken:           creds.AccessToken,
		RefreshToken:          creds.RefreshToken,
		AccessTokenExpiresAt:  tokenExpiration(creds.AccessToken, creds.ExpiresAt),
		RefreshTokenExpiresAt: tokenExpiration(creds.RefreshToken, creds.RefreshExpiresAt),
	}

	c.rotated = rotated

	return c.store.RefreshCredentials(rotated, c.refreshing.RefreshToken)
}

func (c *credentialsAdapter) ClearCredentials() error {
	return c.store.ClearCredentials()
}

// tokenExpiration reads the expiry claim of a JWT, falling back to the provided value.
func tokenExpiration(token string, fallback time.Time) time.Time {
	expiration, err := auth.TokenExpirationDate(token)
	if err != nil {
		log.Debugf("[auth] Read token expiration err: %v", err)

		return fallback
	}

	return expiration
}

// tokenExchanger refreshes the access token. Easee requires the expired access token alongside
// the refresh token, and rejects the pair unless both belong to the same session, so it is looked
// up by the refresh token the framework chose rather than read off the store - a login landing in
// between, or a rotation the store refused, would otherwise pair two different sessions.
type tokenExchanger struct {
	http     HTTPClient
	snapshot *credentialsAdapter
}

func (e *tokenExchanger) ExchangeRefreshToken(refreshToken string) (*auth.OAuth2TokenResponse, error) {
	stored := e.snapshot.refreshing
	session := e.snapshot.sessionFor(refreshToken)

	var loginErr error
	if stored.Password != "" && !session.RefreshTokenExpiresAt.IsZero() && time.Until(session.RefreshTokenExpiresAt) < reloginLead {
		response, err := e.relogin(stored, "session ends at "+session.RefreshTokenExpiresAt.Local().Format(time.RFC3339))
		if err == nil || time.Until(session.RefreshTokenExpiresAt) <= 0 {
			return response, err
		}

		log.Warnf("[auth] Log in again err, refresh instead: %v", err)
		loginErr = err
	}

	credentials, err := e.http.RefreshToken(session.AccessToken, refreshToken)
	if errors.Is(err, httpclient.ErrUnauthorized) && stored.Password != "" {
		if loginErr != nil {
			return nil, loginErr
		}

		return e.relogin(stored, "refresh rejected")
	}

	if err != nil {
		return nil, err
	}

	return oauth2Response(credentials), nil
}

// relogin starts a new session with the stored password. Its result goes through the same
// guarded write as a refresh, so a logout or login landing meanwhile wins. A password Easee
// refuses is forgotten at once: Easee locks the account after repeated failed logins.
func (e *tokenExchanger) relogin(stored config.Credentials, reason string) (*auth.OAuth2TokenResponse, error) {
	log.Infof("[auth] Log in again with the stored password: %s", reason)

	credentials, err := e.http.Login(string(stored.Username), string(stored.Password))
	if errors.Is(err, ErrInvalidCredentials) {
		if forgetErr := e.snapshot.store.ForgetPassword(stored.Username, stored.Password); forgetErr != nil {
			log.Errorf("[auth] Forget the rejected password err: %v", forgetErr)
		}

		return nil, fmt.Errorf("stored password rejected: %w: %w", err, httpclient.ErrUnauthorized)
	}

	if err != nil {
		return nil, err
	}

	return oauth2Response(credentials), nil
}

func oauth2Response(credentials *model.Credentials) *auth.OAuth2TokenResponse {
	return &auth.OAuth2TokenResponse{
		AccessToken:  credentials.AccessToken,
		ExpiresIn:    credentials.ExpiresIn,
		RefreshToken: credentials.RefreshToken,
	}
}

func credentialsFromResponse(credentials *model.Credentials) config.Credentials {
	return config.Credentials{
		AccessToken:           credentials.AccessToken,
		RefreshToken:          credentials.RefreshToken,
		AccessTokenExpiresAt:  accessTokenExpiry(credentials),
		RefreshTokenExpiresAt: tokenExpiration(credentials.RefreshToken, time.Time{}),
	}
}

func accessTokenExpiry(credentials *model.Credentials) time.Time {
	return tokenExpiration(credentials.AccessToken, time.Now().Add(time.Duration(credentials.ExpiresIn)*time.Second))
}
