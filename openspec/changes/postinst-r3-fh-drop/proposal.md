# postinst removes planted secrets links as easee

## Why
- `set_data_modes` removes a symlink at `data/secrets.json`, `data/secrets.json.bak` or `data/config.json.bak` with
  a root `rm -f "$f"`. The path is two levels below the easee-writable data root, so `rm` resolves `data/` again
  after the `[ -L ]` check: an `easee` process alive during configure can swap `data/` for a symlink into a
  root-owned directory and have root unlink an entry there (TOCTOU). The `[ -L ]` test is no mitigation.
- The packaging spec still says the data-tree mode pass runs as root and leaves issue 54 open; PR #251 already moved
  that pass under `fh-drop easee`.

## What Changes
- The planted-link `rm -f` runs as `easee` through `fh-drop`; the warning stays.
- The packaging requirement "Symlink Defences In postinst" says the removal runs as `easee` and drops the issue 54
  paragraph; issue 54 is archived.

## Impact
- Affected specs: `packaging`
- Affected code: `package/debian/DEBIAN/postinst` (`set_data_modes`)
- Tests: `src/cmd/postinst_script_internal_test.go`
