## MODIFIED Requirements

### Requirement: Easee HTTP Requests
Every call to the Easee REST API other than the login and the token refresh SHALL carry the header
`Authorization: Bearer <access token>` and go to the configured `easee_base_url`. The commands SHALL be sent as:
- dynamic (offered) current: `POST /api/chargers/{id}/commands/set_dynamic_charger_current` with
  `{"amps": <A>, "minutes": 0}`, whole amperes; `minutes` 0 keeps the limit until the next write, a reboot or an
  unplug. Easee deprecated the `dynamicChargerCurrent` setting this replaces (issue 59, Easee, 2026-12-04);
- max current: `POST /api/chargers/{id}/settings` with `{"maxChargerCurrent": <A>}`;
- stop: `POST /api/chargers/{id}/commands/pause_charging` with no body and no content type;
- cable lock: `POST /api/chargers/{id}/commands/lock_state` with `{"state": <bool>}`;
- phase mode: `POST /api/chargers/{id}/commands/set_phase_mode` with `{"phaseMode": <1|2|3>}`.

A command with a body SHALL carry the content type `application/*+json`. The reads SHALL be `GET /api/chargers`,
`GET /api/chargers/{id}/config`, `GET /api/chargers/{id}/site`,
`GET /api/chargers/{id}/details?alwaysGetChargerAccessLevel=false` and the ping `GET /api/accounts/profile`; each SHALL
succeed only on 200, and any other status SHALL be logged with the response body and returned as an error naming
the status code. A read whose body does not decode SHALL fail.

#### Scenario: offered current written
- **WHEN** 10 A is written as the dynamic current of charger `XX12345`
- **THEN** `POST /api/chargers/XX12345/commands/set_dynamic_charger_current` is sent with
  `{"amps":10,"minutes":0}` and the bearer token

#### Scenario: stop sent
- **WHEN** a stop is sent for charger `XX12345`
- **THEN** `POST /api/chargers/XX12345/commands/pause_charging` is sent with no body

#### Scenario: read answered with an error
- **WHEN** `GET /api/chargers/XX12345/config` is answered with 500
- **THEN** the body is logged and an error naming status code 500 is returned

#### Scenario: ping
- **WHEN** Easee is pinged
- **THEN** `GET /api/accounts/profile` is sent with the bearer token and the ping succeeds only when it is answered 200 with a body that decodes

#### Scenario: ping refused
- **WHEN** the ping is answered 401 or 403
- **THEN** it fails with the error code `unauthorized`

### Requirement: Command Response Codes
The Easee command endpoints for max current and stop charging SHALL be
treated as successful only on HTTP 202. The dynamic-current, set-phase-mode and cable-lock endpoints SHALL accept
both 200 and 202: dynamic current is documented as 200 and not yet observed (issue 59), and Easee has been observed
answering set-phase-mode, documented as 200, with 202, and cable-lock, expected to answer 202, with 200. Any other
status SHALL be logged with its body and returned as an error.

#### Scenario: unexpected status on a command
- **WHEN** a command endpoint answers a status outside its accepted set
- **THEN** the response body is logged and an error naming the command is returned

#### Scenario: dynamic current answered 200 or 202
- **WHEN** the dynamic-current write is answered 200, or 202
- **THEN** the write succeeds
