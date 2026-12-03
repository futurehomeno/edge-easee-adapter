## ADDED Requirements

### Requirement: Easee Deprecation Warning
When an answer of the Easee REST API, whatever its status, carries a `Deprecation` or a `Sunset`
header, the HTTP client SHALL log a warning naming the method, the path with every segment that
holds a digit (a charger ID) replaced by `{id}`, and the values of the `Deprecation`, `Sunset` and
`Link` headers. It SHALL log it once per method and path for the life of the process.

#### Scenario: endpoint flagged deprecated
- **WHEN** `GET /api/chargers/XX12345/config` is answered with `Deprecation`, `Sunset` and `Link` headers
- **THEN** one warning naming `GET /api/chargers/{id}/config` and the three values is logged

#### Scenario: same endpoint for another charger
- **WHEN** `GET /api/chargers/YY67890/config` is answered with the same headers afterwards
- **THEN** no new warning is logged

#### Scenario: only a Sunset header
- **WHEN** `POST /api/chargers/XX12345/settings` is answered with a `Sunset` header only
- **THEN** one warning naming `POST /api/chargers/{id}/settings` and the `Sunset` value is logged

#### Scenario: redirected answer
- **WHEN** `GET /api/accounts/profile` is redirected to `GET /api/accounts/me`, which answers with a `Deprecation` header
- **THEN** one warning naming `GET /api/accounts/me`, the path that answered, is logged

#### Scenario: no deprecation header
- **WHEN** an answer carries neither `Deprecation` nor `Sunset`
- **THEN** nothing is logged
