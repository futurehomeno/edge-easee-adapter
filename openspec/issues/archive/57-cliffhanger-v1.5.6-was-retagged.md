# 57 cliffhanger v1.5.6 was retagged

## What happened
The adapter pins `github.com/futurehomeno/cliffhanger v1.5.6` (PR 245). That tag was moved after its
first publication: first on `56290ad`, now on `dfdf052`. `src/go.sum` holds the hash of the current
content (`h1:m7GTNt7PMAYG4lvlU/mXp80wyP8UIaF5JhFmdVke8Vs=`). The public Go proxy and checksum
database may still hold the first content.

## How to reproduce
Build without `GOPRIVATE=github.com/futurehomeno/*`: `go mod download` can report a checksum
mismatch for `cliffhanger@v1.5.6`.

## State
Accepted: `v1.5.6` is kept and no `v1.5.7` is tagged for this (decided on edge-zaptec-adapter#223,
2026-11-30). The CI workflow sets `GOPRIVATE` for every job (`.github/workflows/go.yml`, workflow-level `env`), and so do the developer
machines.

## What would close it
The next cliffhanger release the adapter pins, a tag that was never moved.

## Outcome (2026-12-03)
Accepted by the user: `v1.5.6` stays pinned, with `GOPRIVATE` set in CI and on the developer machines. The next
cliffhanger bump retires it.
