package utils

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseEnvFile(t *testing.T) {
	vars, err := parseEnvFile("# comment\n" +
		"export OTHER='x'\n" +
		"export ADMIN_TOKEN='a'\\''b c'\n" +
		"export\tTAB='t'\n" +
		"export   SPACES='s'   # trailing comment\n" +
		"export KEY='-----BEGIN-----\\nabc\\n-----END-----\\n'\n" +
		"export MULTI='line1\nADMIN_TOKEN=not-an-assignment\nline3'\n" +
		"DQ=\"q\\\"uote \\\\ \\$x\"\n" +
		"PLAIN=v1\n" +
		"ESC=a\\ b\n" +
		"CAT='a'\"b\"c\n" +
		"EMPTY=\n" +
		"not an assignment\n" +
		"A='1'\nA='2'\n")
	require.NoError(t, err)
	assert.Equal(t, "a'b c", vars["ADMIN_TOKEN"], "continuation line of MULTI must not count as an assignment")
	assert.Equal(t, "x", vars["OTHER"])
	assert.Equal(t, "t", vars["TAB"])
	assert.Equal(t, "s", vars["SPACES"])
	assert.Equal(t, `-----BEGIN-----\nabc\n-----END-----\n`, vars["KEY"])
	assert.Equal(t, "line1\nADMIN_TOKEN=not-an-assignment\nline3", vars["MULTI"])
	assert.Equal(t, `q"uote \ $x`, vars["DQ"])
	assert.Equal(t, "v1", vars["PLAIN"])
	assert.Equal(t, "a b", vars["ESC"])
	assert.Equal(t, "abc", vars["CAT"])
	assert.Equal(t, "", vars["EMPTY"])
	assert.Equal(t, "2", vars["A"], "last assignment wins")

	_, err = parseEnvFile("export ADMIN_TOKEN='s3cret\n")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cret")
	_, err = parseEnvFile("X=\"s3cret\n")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cret")
}

func writeEnvFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "env")
	require.NoError(t, os.WriteFile(p, []byte(content), mode))
	return p
}

func TestLoadSecretsEnvFile(t *testing.T) {
	t.Setenv(SecretsEnvFileEnv, writeEnvFile(t, "export ADMIN_TOKEN='from-file'\nexport APP_PORT='9000'\nexport OTHER_SECRET='z'\n", 0o600))
	t.Setenv(AdminTokenEnv, "stale-container-env")
	t.Setenv(AdminAuthRequiredEnv, "true")
	t.Setenv("APP_PORT", "")
	t.Setenv("OTHER_SECRET", "")
	require.NoError(t, LoadSecretsEnvFile())
	tok, err := AdminToken()
	require.NoError(t, err)
	assert.Equal(t, "from-file", tok, "file overrides the container env, as the start command's source does")
	assert.Equal(t, "9000", os.Getenv("APP_PORT"))
	assert.Equal(t, "", os.Getenv("OTHER_SECRET"), "only the admin variables are applied")

	// Missing file: container env unchanged, no error.
	t.Setenv(SecretsEnvFileEnv, filepath.Join(t.TempDir(), "nope"))
	t.Setenv(AdminTokenEnv, "")
	require.NoError(t, LoadSecretsEnvFile())
	_, err = AdminToken()
	assert.ErrorIs(t, err, ErrAdminTokenRequired)

	// Unparsable file: error without the value.
	t.Setenv(SecretsEnvFileEnv, writeEnvFile(t, "export ADMIN_TOKEN='s3cret\n", 0o600))
	err = LoadSecretsEnvFile()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cret")
}
