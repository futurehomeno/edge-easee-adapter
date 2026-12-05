## MODIFIED Requirements

### Requirement: Thing State Refresh At Creation
Thing creation SHALL refresh the charger state from `/api/chargers/{id}/config` and
`/api/chargers/{id}/site`, persisting the refreshed state. When a refresh fails for any reason but
the persisted state already holds the data that refresh would supply (`IsConfigUpdateNeeded` /
`IsSiteUpdateNeeded` returns false), the error SHALL be logged as a warning with the charger ID and
not returned, and the stored data kept. Any other refresh failure SHALL be logged as a warning and
the thing SHALL still be created from the stored state, with the state NOT persisted, so a stored
state that failed to load is not overwritten with zeros. A refresh failure SHALL NOT abort creation:
things are created in a loop that stops at the first error, so one unreachable charger would
otherwise take every remaining charger with it.

#### Scenario: refresh fails and the state still needs that update
- **WHEN** the state refresh fails for any reason and the state still needs that update
- **THEN** a warning is logged, the thing is created from the stored state, and the state is not
  written back

#### Scenario: refresh fails but the stored state already holds the data
- **WHEN** the state refresh fails for any reason but the stored state already holds the data
- **THEN** a warning naming the charger and the error is logged, the error is not returned, and the
  thing is created from the stored state

#### Scenario: stored state unreadable
- **WHEN** the persisted state cannot be decoded
- **THEN** a warning is logged and an empty state is used as the starting point
