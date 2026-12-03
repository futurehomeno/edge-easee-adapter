# Password login is flagged by Easee as a security risk

Found 2026-12-03 while replacing the removed `/health` probe. Watch item, nothing to change yet.

## What is known
Measured (Easee docs, 2026-12-03):
- https://developer.easee.com/docs/oauth-20-integration-guide.md (updated 2026-11-27): partners
  collecting user credentials and using the login endpoint "poses security risks"; OAuth 2.0 is
  "exclusively available to approved integration partners representing a legally registered
  company".
- https://developer.easee.com/docs/authentication-1.md (updated 2026-11-27): the refresh token is
  there so automated systems need not store and resend the username and password, and failed
  login or refresh requests must back off exponentially.

Measured (code): the adapter logs in with the user's password and, while a password is stored,
logs in again with it before the 60-day session ends (`cloud-authentication` spec, Re-login With
Stored Password).

Assumed: Easee may restrict or remove the password login for integrations later; nothing announces
a date.

## What would close it
An OAuth partner agreement for Futurehome and a change to the OAuth login, or Easee stating the
password login stays.
