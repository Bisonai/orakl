package secrets

import (
	"os"
)

// GetSecret returns the value of the environment variable key ("" if unset).
// Secrets are provided to every service as plain env vars.
func GetSecret(key string) string {
	return os.Getenv(key)
}
