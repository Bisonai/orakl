package utils

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeEnvFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "env")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func TestEnvFileValue(t *testing.T) {
	p := writeEnvFile(t, "export OTHER='x'\n"+
		"export ADMIN_TOKEN='a'\\''b c'\n"+
		"export KEY='-----BEGIN-----\\nabc\\n-----END-----\\n'\n"+
		"PLAIN=v1\n")
	assert.Equal(t, "a'b c", envFileValue(p, "ADMIN_TOKEN"))
	assert.Equal(t, `-----BEGIN-----\nabc\n-----END-----\n`, envFileValue(p, "KEY"))
	assert.Equal(t, "v1", envFileValue(p, "PLAIN"))
	assert.Equal(t, "x", envFileValue(p, "OTHER"))
	assert.Equal(t, "", envFileValue(p, "MISSING"))
	assert.Equal(t, "", envFileValue(p, "ADMIN"), "prefix of a name must not match")
	assert.Equal(t, "", envFileValue(filepath.Join(t.TempDir(), "nope"), "ADMIN_TOKEN"))
	assert.Equal(t, "2", envFileValue(writeEnvFile(t, "export A='1'\nexport A='2'\n"), "A"), "last assignment wins")
}

func TestCLIAdminToken(t *testing.T) {
	file := writeEnvFile(t, "export ADMIN_TOKEN='from-file'\n")
	t.Setenv(AdminSecretsEnvFileEnv, file)
	t.Setenv(AdminAuthRequiredEnv, "true")

	t.Setenv(AdminTokenEnv, "from-env")
	tok, err := CLIAdminToken()
	require.NoError(t, err)
	assert.Equal(t, "from-env", tok, "env wins over the file")

	t.Setenv(AdminTokenEnv, "")
	tok, err = CLIAdminToken()
	require.NoError(t, err)
	assert.Equal(t, "from-file", tok)

	t.Setenv(AdminSecretsEnvFileEnv, filepath.Join(t.TempDir(), "nope"))
	_, err = CLIAdminToken()
	assert.ErrorIs(t, err, ErrAdminTokenRequired)

	t.Setenv(AdminAuthRequiredEnv, "false")
	tok, err = CLIAdminToken()
	require.NoError(t, err)
	assert.Equal(t, "", tok)
}
