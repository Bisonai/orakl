package configfetch

import (
	"testing"

	errorsentinel "bisonai.com/orakl/node/pkg/error"
	"github.com/stretchr/testify/assert"
)

func TestValidate(t *testing.T) {
	name := func(s string) string { return s }
	assert.NoError(t, Validate([]string{"A", "B"}, name))
	for label, entries := range map[string][]string{
		"nil":       nil,
		"empty":     {},
		"no name":   {"A", ""},
		"duplicate": {"A", "B", "A"},
	} {
		assert.ErrorIs(t, Validate(entries, name), errorsentinel.ErrInvalidConfigBundle, label)
	}
}
