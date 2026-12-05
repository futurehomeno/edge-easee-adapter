## 1. Planted secrets links removed as easee
- [x] 1.1 Test: `set_data_modes` with planted links removes them through `fh-drop easee rm -f`, never with a root `rm`
- [x] 1.2 postinst runs the removal through `fh-drop easee`
- [x] 1.3 `postinst-lint.sh package/debian/DEBIAN` prints nothing

## 2. Closed directories opened before descent
- [x] 2.1 Test: a directory below one closed to easee ends 0755 (`TestPostinst_DataModesOpenClosedSubtree`)
- [x] 2.2 The directory pass runs `chmod` once per directory (`-exec … \;`)

## 3. Close
- [x] 3.1 Packaging spec: drop the issue 54 limitation; archive issue 54
- [ ] 3.2 Archive the change once merged
