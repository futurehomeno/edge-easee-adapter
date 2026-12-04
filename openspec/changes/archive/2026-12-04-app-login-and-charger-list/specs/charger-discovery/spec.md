## RENAMED Requirements
- FROM: `### Requirement: Manifest Charger List Cache`
- TO: `### Requirement: Charger List Cache`

## MODIFIED Requirements

### Requirement: Charger List Cache
Every read of the charger list - the manifest device selector, `Configure`, the login seeding and the re-seed at
initialization - SHALL go through one cache that reuses a successfully fetched list for 1 minute, because Easee
limits `GET /api/chargers` to 2 requests a minute and setup sends the login, the manifest polls and `Configure` close
together. A failed fetch SHALL NOT be cached. A login SHALL drop the cached list once the authenticator has accepted it
and before it seeds the chargers, so a list read with the previous session is never reused; a refused login SHALL
keep it, because the session it was read with stays; a logout and an uninstall SHALL drop it too. A re-seed refused because selected chargers are missing from the list SHALL drop it, so each attempt of the
retry budget judges a fresh list.

#### Scenario: back-to-back manifest requests
- **WHEN** the manifest is requested twice within 1 minute while authenticated
- **THEN** the chargers are fetched from Easee once

#### Scenario: configure after the manifest
- **WHEN** the manifest is requested and the selection is configured within 1 minute
- **THEN** the chargers are fetched from Easee once

#### Scenario: login fetches fresh
- **WHEN** a login succeeds while the cached list is less than a minute old
- **THEN** the chargers are fetched again before they are seeded, and a manifest requested right after reuses
  that list

#### Scenario: cache expired, failed or account changed
- **WHEN** the previous fetch failed, is older than 1 minute, or a successful login, a logout or an uninstall
  happened since
- **THEN** the next read fetches the chargers again

#### Scenario: refused login keeps the list
- **WHEN** a login is refused while the cached list is less than a minute old
- **THEN** a manifest requested right after reuses that list

#### Scenario: partial list refused
- **WHEN** a re-seed is refused because a selected charger is missing from the cached list
- **THEN** the next attempt fetches the chargers again
