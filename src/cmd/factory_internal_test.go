package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadCredentialsStore_unreadableFileLogsTheErrorAndStartsLoggedOut(t *testing.T) {
	hook := new(logtest.Hook)
	previous := log.StandardLogger().ReplaceHooks(log.LevelHooks{})
	log.AddHook(hook)
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previous) })

	body := []byte(`{"accessToken": "s3cr3t"`)
	workDir := t.TempDir()
	path := filepath.Join(workDir, "data", "secrets.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, body, 0o600))

	store := loadCredentialsStore(workDir)

	assert.True(t, store.Credentials().Empty())
	assert.FileExists(t, path)

	var messages []string
	for _, entry := range hook.AllEntries() {
		messages = append(messages, entry.Message)
		assert.NotContains(t, entry.Message, "s3cr3t")
	}

	assert.Contains(t, messages, fmt.Sprintf(
		"[config] Load credentials failed, starting logged out: storage: cannot unmarshal the secrets file at path %s (%d bytes): not valid JSON", path, len(body)))
}
