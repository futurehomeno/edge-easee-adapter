## ADDED Requirements

### Requirement: A refused request keeps its connection

When Easee refuses a request, the adapter SHALL keep at most the first 1 KiB of the response body for the log and SHALL
read the rest to the end, up to 64 KiB, so the HTTP connection can be reused.

#### Scenario: Refused request with a long body

- **WHEN** Easee answers two requests in a row with an error status and a 4 KiB body
- **THEN** both requests go over the same connection
