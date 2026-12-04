## 1. Unchanged offered current (issue 3)
- [x] 1.1 Test: a repeat 60 s after the last request is skipped while the charger reports it, and
      written when the charger reports another value
- [x] 1.2 `setOfferedCurrent` compares against the reported dynamic current past the wait window
- [x] 1.3 Test: a repeat past the window is written while the charger is not connected, the echo may
      be stale; the echo is trusted only while it is connected (PR 254 review, round 4)

## 2. Repeated sub-minimum values (issue 32)
- [x] 2.1 Test: a second sub-minimum value while the charger does not report charging sends no pause
      and no re-sync; while it reports charging, the pause is sent again
- [x] 2.2 Test: a sub-minimum value after a start pauses again before the charger reports charging
- [x] 2.3 The sub-minimum path returns early on an owned pause and a charger not charging; a start
      clears the pause memory
- [x] 2.4 Test: a refused deferred pause is sent again by the next sub-minimum value while the
      charger does not report charging; `sendPending` clears the pause memory when a lone deferred
      stop fails (PR 254 review)
- [x] 2.5 Test: a refused pause keeps the memory of a newer pause waiting in the channel; a repeated
      sub-minimum value displaces a waiting phase-bounce resume. The refusal clears the memory only
      when no command waits or was sent since; the early return requires an empty channel (PR 254
      review, round 2)

## 3. Slow session floor (issue 53)
- [x] 3.1 Test: a slow session resumed without a mode with 3 A kept starts at the minimum; a slow
      start with no slow current configured and 3 A cached too
- [x] 3.2 `StartChargepointCharging` raises a slow session's current below the minimum to it

## 4. Records
- [x] 4.1 Issues 3, 32 and 53 archived; issue 67 for a configured slow current below the minimum
