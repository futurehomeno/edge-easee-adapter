package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const postinstScript = "../../package/debian/DEBIAN/postinst"

func TestPostinst_UpgradedUserMovesToFuturehomeGroup(t *testing.T) {
	t.Parallel()

	_, calls := runAddUserAndGroup(t, "")

	assert.Equal(t, "usermod -g futurehome easee\n", calls)
}

func TestPostinst_FailedGroupMoveWarns(t *testing.T) {
	t.Parallel()

	out, calls := runAddUserAndGroup(t, "exit 1")

	assert.Equal(t, "usermod -g futurehome easee\n", calls)
	assert.Contains(t, out, "Warning: could not move easee to the futurehome group")
}

func TestPostinst_DataModesGiveMigratedFilesFuturehomeGroup(t *testing.T) {
	t.Parallel()

	_, calls := runPostinst(t, "set_data_modes", map[string]string{
		"chown": `echo "chown $*" >> "$CALLS"`,
		"find":  "exit 0",
		"rm":    "exit 0",
	})

	assert.Equal(t, "chown -R easee:futurehome /var/lib/futurehome/easee\n", calls)
}

func TestPostinst_FailedDataChownWarns(t *testing.T) {
	t.Parallel()

	out, _ := runPostinst(t, "set_data_modes", map[string]string{
		"chown": `echo "chown $*" >> "$CALLS"` + "\nexit 1",
		"find":  "exit 0",
		"rm":    "exit 0",
	})

	assert.Contains(t, out, "Warning: could not give the migrated data group futurehome")
}

func runAddUserAndGroup(t *testing.T, usermodExit string) (out, calls string) {
	t.Helper()

	return runPostinst(t, "add_user_and_group", map[string]string{
		"getent":   "exit 0",
		"usermod":  `echo "usermod $*" >> "$CALLS"` + "\n" + usermodExit,
		"adduser":  `echo "adduser $*" >> "$CALLS"`,
		"addgroup": `echo "addgroup $*" >> "$CALLS"`,
	})
}

func runPostinst(t *testing.T, fn string, stubs map[string]string) (out, calls string) {
	t.Helper()

	bin := t.TempDir()
	callsFile := filepath.Join(bin, "calls")

	for name, body := range stubs {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755)) //nolint:gosec // test stub must be executable
	}

	// Only the functions: the dispatch at the bottom would run the whole configure as root.
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `eval "$(sed '/^case /,$d' "$0")"; eval "$1"`, postinstScript, fn) //nolint:gosec // fn is shell code from the tests
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "CALLS="+callsFile)

	b, err := cmd.CombinedOutput()
	require.NoError(t, err, string(b))

	got, err := os.ReadFile(callsFile) //nolint:gosec
	require.NoError(t, err, "nothing was called")

	return string(b), string(got)
}

func TestPostinst_DataModesRunAsEasee(t *testing.T) {
	t.Parallel()

	_, calls := runPostinst(t, "set_data_modes", map[string]string{
		"chown":   "exit 0",
		"find":    `echo "root find $*" >> "$CALLS"`,
		"fh-drop": `echo "fh-drop $*" >> "$CALLS"`,
		"rm":      "exit 0",
	})

	assert.NotContains(t, calls, "root find")
	assert.Contains(t, calls, "fh-drop easee find /var/lib/futurehome/easee -type d -exec chmod u=rwx,go=rx {} ;\n")
	assert.Contains(t, calls, "fh-drop easee find /var/lib/futurehome/easee -type f -exec chmod go-w {} +\n")
}

// easee, unlike root, can only descend into a directory once its mode is fixed.
func TestPostinst_DataModesOpenClosedSubtree(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	closed := filepath.Join(root, "data", "closed")
	nested := filepath.Join(closed, "nested")
	require.NoError(t, os.MkdirAll(nested, 0o755)) //nolint:gosec
	require.NoError(t, os.Chmod(nested, 0o777))    //nolint:gosec // the pass must narrow it
	require.NoError(t, os.Chmod(closed, 0o000))
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) }) //nolint:gosec

	runPostinst(t, "NEW_DATA='"+root+"'; set_data_modes", map[string]string{
		"chown":   `echo "root chown $*" >> "$CALLS"`,
		"fh-drop": `shift; exec "$@"`,
	})

	info, err := os.Stat(nested)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "a directory below a closed one must be fixed too")
}

func TestPostinst_LogModesRunAsEasee(t *testing.T) {
	t.Parallel()

	_, calls := runPostinst(t, "set_ownership", map[string]string{
		"mktemp":  "exit 1",
		"chown":   "exit 0",
		"chmod":   `echo "root chmod $*" >> "$CALLS"`,
		"fh-drop": `echo "fh-drop $*" >> "$CALLS"`,
	})

	assert.Equal(t, "fh-drop easee chmod -R u=rwX,go=rX /var/log/futurehome/easee\n", calls)
}

func TestPostinst_PlantedSecretsLinksRemovedAsEasee(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	data := filepath.Join(root, "data")
	require.NoError(t, os.Mkdir(data, 0o755)) //nolint:gosec
	names := []string{"secrets.json", "secrets.json.bak", "config.json.bak"}
	for _, n := range names {
		require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(data, n)))
	}

	out, calls := runPostinst(t, "NEW_DATA='"+root+"'; set_data_modes", map[string]string{
		"chown":   "exit 0",
		"rm":      `echo "root rm $*" >> "$CALLS"`,
		"fh-drop": `echo "fh-drop $*" >> "$CALLS"`,
	})

	assert.NotContains(t, calls, "root rm")
	for _, n := range names {
		f := filepath.Join(data, n)
		assert.Contains(t, calls, "fh-drop easee rm -f "+f+"\n")
		assert.Contains(t, out, "Warning: "+f+" is a symlink, removing")
	}
}
