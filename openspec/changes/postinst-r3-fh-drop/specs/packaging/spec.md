## MODIFIED Requirements
### Requirement: Symlink Defences In postinst
Because the data root and the log directory are writable by `easee`, postinst, running as root, SHALL NOT follow
a symlink planted there:
- the defaults symlink SHALL be re-created on every configure when it does not point at
  `/usr/share/futurehome/easee/defaults`, whatever sits at its path;
- a symlink at `data/` SHALL be removed with a warning and replaced by a real directory; when `data/` is still not a
  real directory afterwards, postinst SHALL fail. The removal runs after the migration, so a symlink at `data/` that
  resolves to a directory makes the migration see `data/` as present and skip;
- a symlink at `easee.log` SHALL be removed with a warning, and the log file SHALL be created in the root-owned
  parent and hard-linked into place, which fails rather than follows when anything already sits at the path; postinst
  ignores that failure, so a directory or other non-symlink left at `easee.log` stays and no log file is created;
- a symlink at `data/secrets.json`, `data/secrets.json.bak` or `data/config.json.bak` SHALL be removed with a
  warning, by `easee` through `fh-drop`, never by root, because a root `rm` would resolve `data/` again after the
  check; postinst SHALL NOT change the mode of those files by path; the adapter sets their mode when it starts
  (configuration "Secret File Modes Pinned At Startup").

#### Scenario: defaults replaced by a directory
- **WHEN** `/var/lib/futurehome/easee/defaults` is a real directory or points elsewhere
- **THEN** postinst replaces it with the symlink to `/usr/share/futurehome/easee/defaults`

#### Scenario: planted data symlink
- **WHEN** `data/` is a symlink at configure
- **THEN** postinst warns, removes the link and creates a real `data/` directory, leaving the link target untouched

#### Scenario: planted log symlink
- **WHEN** `easee.log` is a symlink at configure
- **THEN** postinst warns and removes it, and the file it pointed at is neither created, re-owned nor re-moded

#### Scenario: planted secrets symlink
- **WHEN** `data/secrets.json` is a symlink after the migration
- **THEN** postinst warns and removes it as `easee` through `fh-drop`, and root runs no `rm` under `data/`

#### Scenario: directory closed to easee
- **WHEN** a directory under the data root has mode 0000 at configure
- **THEN** the directory pass, run as `easee` one directory at a time, opens it to 0755 before descending, so the
  directories below it end 0755 too
