## Why

A refused Easee request keeps the first 1 KiB of the response body for the log and closed the rest unread. Go's HTTP
transport does not reuse a connection whose body was not read to the end, so every refused request with a longer body
cost a new TCP and TLS handshake. Raised by the review bot on PR #222.

## What Changes

- The rest of a refused response's body is read and discarded, so the connection goes back to the pool.

## Impact

- `src/internal/api/http.go` (`handleFailedResponse`).
