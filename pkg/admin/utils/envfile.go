package utils

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// SecretsEnvFileEnv overrides the path of the secrets env file read by
// LoadSecretsEnvFile (default DefaultSecretsEnvFile).
const SecretsEnvFileEnv = "ADMIN_SECRETS_ENV_FILE"

// DefaultSecretsEnvFile is where an init container may write the node's
// secrets as `export NAME='value'` lines for the start command to source.
const DefaultSecretsEnvFile = "/secrets/env"

// secretsEnvFileNames are the variables `nodebin admin` takes from the
// secrets env file.
var secretsEnvFileNames = []string{AdminTokenEnv, AdminAuthRequiredEnv, "APP_PORT"}

// LoadSecretsEnvFile gives `nodebin admin` the same view as the node process:
// the start command sources the secrets env file after the container env is
// set, so a value from the file overrides the container env. Only
// ADMIN_TOKEN, ADMIN_AUTH_REQUIRED and APP_PORT are applied. A missing file is
// not an error; an unreadable or unparsable one is (values are never included).
func LoadSecretsEnvFile() error {
	path := os.Getenv(SecretsEnvFileEnv)
	if path == "" {
		path = DefaultSecretsEnvFile
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read secrets env file %s: %w", path, err)
	}
	vars, err := parseEnvFile(string(data))
	if err != nil {
		return fmt.Errorf("parse secrets env file %s: %w", path, err)
	}
	for _, name := range secretsEnvFileNames {
		if v, ok := vars[name]; ok {
			if err := os.Setenv(name, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// parseEnvFile parses `[export] NAME=value` assignments as the shell would for
// the forms an env file uses: single-quoted (may span lines), double-quoted
// (backslash escapes \" \\ \$ \` and line continuation), backslash-escaped or
// bare words, concatenated; `#` comments and blank lines. Later assignments
// win. Lines that are not assignments are skipped. Errors never include values.
func parseEnvFile(data string) (map[string]string, error) {
	vars := map[string]string{}
	i, n, line := 0, len(data), 1
	skipLine := func() {
		for i < n && data[i] != '\n' {
			i++
		}
	}
	for i < n {
		for i < n && (data[i] == ' ' || data[i] == '\t' || data[i] == '\r' || data[i] == '\n') {
			if data[i] == '\n' {
				line++
			}
			i++
		}
		if i >= n {
			break
		}
		if data[i] == '#' {
			skipLine()
			continue
		}
		if strings.HasPrefix(data[i:], "export") && i+6 < n && (data[i+6] == ' ' || data[i+6] == '\t') {
			i += 6
			for i < n && (data[i] == ' ' || data[i] == '\t') {
				i++
			}
		}
		start := i
		for i < n && (data[i] == '_' || ('A' <= data[i] && data[i] <= 'Z') || ('a' <= data[i] && data[i] <= 'z') || (i > start && '0' <= data[i] && data[i] <= '9')) {
			i++
		}
		name := data[start:i]
		if name == "" || i >= n || data[i] != '=' {
			skipLine()
			continue
		}
		i++
		var b strings.Builder
		startLine := line
	word:
		for i < n {
			switch c := data[i]; c {
			case ' ', '\t', '\r', '\n', ';':
				break word
			case '\'':
				end := strings.IndexByte(data[i+1:], '\'')
				if end < 0 {
					return nil, fmt.Errorf("line %d: unterminated single quote in %s", startLine, name)
				}
				v := data[i+1 : i+1+end]
				line += strings.Count(v, "\n")
				b.WriteString(v)
				i += end + 2
			case '"':
				i++
				closed := false
				for i < n {
					c := data[i]
					if c == '"' {
						closed = true
						i++
						break
					}
					if c == '\\' && i+1 < n {
						switch data[i+1] {
						case '"', '\\', '$', '`':
							b.WriteByte(data[i+1])
							i += 2
							continue
						case '\n':
							line++
							i += 2
							continue
						}
					}
					if c == '\n' {
						line++
					}
					b.WriteByte(c)
					i++
				}
				if !closed {
					return nil, fmt.Errorf("line %d: unterminated double quote in %s", startLine, name)
				}
			case '\\':
				if i+1 < n && data[i+1] != '\n' {
					b.WriteByte(data[i+1])
				} else if i+1 < n {
					line++
				}
				i += 2
			default:
				b.WriteByte(c)
				i++
			}
		}
		vars[name] = b.String()
		skipLine() // trailing comment or anything after the word
	}
	return vars, nil
}
