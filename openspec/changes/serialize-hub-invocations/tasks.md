## 1. One hub call at a time
- [x] 1.1 Test: four concurrent `SubscribeCharger` calls never overlap on the connection, and all succeed although
      their total time exceeds the invoke timeout
- [x] 1.2 `invoke` holds a mutex of its own until the result or the timeout

## 2. Records
- [x] 2.1 Issue 16 archived; issue 66 records the race left for a call that times out before the connection is up

## 3. In the field
- [ ] 3.1 On the next beta, no `unknown invocationID` on sites with two or more chargers
