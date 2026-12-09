package utils

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"bisonai.com/orakl/node/pkg/secrets"
	"github.com/gofiber/fiber/v2"
)

// AdminTokenEnv names the secret (Vault or env) holding the admin API bearer token.
const AdminTokenEnv = "ADMIN_TOKEN"

// AdminAuthRequiredEnv names the env var that makes ADMIN_TOKEN mandatory.
// Parsed with strconv.ParseBool: 1, t, T, TRUE, true, True (required);
// 0, f, F, FALSE, false, False or unset (optional); anything else is an error.
const AdminAuthRequiredEnv = "ADMIN_AUTH_REQUIRED"

// ErrAdminTokenRequired is returned when ADMIN_AUTH_REQUIRED is set but the
// resolved ADMIN_TOKEN is empty (unset, blank, or Vault read failed).
var ErrAdminTokenRequired = errors.New(AdminAuthRequiredEnv + " is true but " + AdminTokenEnv + " is empty or unreadable")

// AdminToken returns the trimmed ADMIN_TOKEN (Vault or env). It fails if
// ADMIN_AUTH_REQUIRED is invalid, or true while the token is empty, so callers
// never run (or call) the admin API unauthenticated by accident.
func AdminToken() (string, error) {
	return resolveAdminToken(secrets.GetSecret(AdminTokenEnv), os.Getenv(AdminAuthRequiredEnv))
}

// AdminSecretsEnvFileEnv overrides the path of the secrets env file read by
// CLIAdminToken (default DefaultAdminSecretsEnvFile).
const AdminSecretsEnvFileEnv = "ADMIN_SECRETS_ENV_FILE"

// DefaultAdminSecretsEnvFile is where an init container may write the node's
// secrets as `export NAME='value'` lines for the start command to source.
const DefaultAdminSecretsEnvFile = "/secrets/env"

// CLIAdminToken is AdminToken for `nodebin admin`. When ADMIN_TOKEN is not in
// Vault or the environment it is read from the secrets env file: the node
// process got it by sourcing that file, but a later `kubectl exec` process
// does not inherit it.
func CLIAdminToken() (string, error) {
	token := secrets.GetSecret(AdminTokenEnv)
	if strings.TrimSpace(token) == "" {
		path := os.Getenv(AdminSecretsEnvFileEnv)
		if path == "" {
			path = DefaultAdminSecretsEnvFile
		}
		token = envFileValue(path, AdminTokenEnv)
	}
	return resolveAdminToken(token, os.Getenv(AdminAuthRequiredEnv))
}

// envFileValue returns the value of name from a shell env file of
// `[export ]NAME='value'` lines (single-quoted shell words; an embedded quote
// is written as quote, backslash, quote, quote) or unquoted `NAME=value`
// lines. A missing or unreadable file, or a missing name, gives "".
func envFileValue(path, name string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	value := ""
	for sc.Scan() {
		line := strings.TrimPrefix(strings.TrimSpace(sc.Text()), "export ")
		v, ok := strings.CutPrefix(line, name+"=")
		if !ok {
			continue
		}
		if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
			v = strings.ReplaceAll(v[1:len(v)-1], `'\''`, "'")
		}
		value = v // last assignment wins, as in the shell
	}
	return value
}

func resolveAdminToken(token, required string) (string, error) {
	token = strings.TrimSpace(token)
	req := false
	if v := strings.TrimSpace(required); v != "" {
		var err error
		if req, err = strconv.ParseBool(v); err != nil {
			// value not echoed: a misplaced secret must not end up in logs
			return "", fmt.Errorf("invalid %s: want true or false (strconv.ParseBool)", AdminAuthRequiredEnv)
		}
	}
	if req && token == "" {
		return "", ErrAdminTokenRequired
	}
	return token, nil
}

// AdminAuth requires `Authorization: Bearer <token>` for state-changing requests
// (every method except GET, HEAD and OPTIONS). Read-only requests stay open so
// probes, metrics scraping and sentinel keep working. Surrounding whitespace in
// token is ignored. An empty token disables the check.
func AdminAuth(token string) fiber.Handler {
	token = strings.TrimSpace(token)
	if token == "" {
		return func(c *fiber.Ctx) error {
			return c.Next()
		}
	}
	want := sha256.Sum256([]byte(token))

	return func(c *fiber.Ctx) error {
		switch c.Method() {
		case fiber.MethodGet, fiber.MethodHead, fiber.MethodOptions:
			return c.Next()
		}

		got, ok := bearerToken(c.Get(fiber.HeaderAuthorization))
		// Hash both sides so the comparison is constant-time regardless of length.
		gotHash := sha256.Sum256([]byte(got))
		if !ok || subtle.ConstantTimeCompare(gotHash[:], want[:]) != 1 {
			return fiber.NewError(fiber.StatusUnauthorized, "missing or invalid admin token")
		}
		return c.Next()
	}
}

func bearerToken(header string) (string, bool) {
	const prefix = "bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(header[len(prefix):]), true
}
