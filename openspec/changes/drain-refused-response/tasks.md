## 1. Drain the refused response

- [x] 1.1 Test: two refused requests with a 4 KiB body use one connection (`TestClient_FailureWithALongBodyKeepsTheConnection`)
- [x] 1.2 `handleFailedResponse` discards the body past the logged 1 KiB
