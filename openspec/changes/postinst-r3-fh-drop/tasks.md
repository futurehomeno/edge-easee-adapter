## 1. Planted secrets links removed as easee
- [x] 1.1 Test: `set_data_modes` with planted links removes them through `fh-drop easee rm -f`, never with a root `rm`
- [x] 1.2 postinst runs the removal through `fh-drop easee`
- [x] 1.3 `postinst-lint.sh package/debian/DEBIAN` prints nothing

## 2. Close
- [x] 2.1 Packaging spec: drop the issue 54 limitation; archive issue 54
- [ ] 2.2 Archive the change once merged
