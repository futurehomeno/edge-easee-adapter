# The end of a user stop compares the hub clock with Easee's

`StopChargepointCharging` stamps the user stop with the hub clock (`clock.Now()`). `EndUserStop`
(`src/internal/db/db.go`), called from `handleChargerState` (`src/internal/signalr/handler.go`), clears it only when the
observation timestamp, on Easee's clock, is after that stamp.

## Repro

- The hub clock runs 2 minutes fast.
- The user stops from the hub, then resumes in the Easee app 1 minute later, or unplugs the car.
- The Charging or Disconnected observation carries a time before the stored stop, so the stop stays. Every later
  `set_current` is only cached while the car charges at whatever Easee chose.

## Open

Stamp the stop on the observation clock (the latest cached charger-state time), or compare with a tolerance? Hubs sync
over NTP, so how often does a hub run minutes off?

Found by /code-review on PR #222.

## Resolved

Change `user-stop-clock-free`: no time is compared. A stop ends on disconnected, or on a change into charging once a
stopped state showed that Easee acted on it (the operator, 2026-12-05).
