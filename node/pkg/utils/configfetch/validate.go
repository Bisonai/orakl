package configfetch

import (
	"fmt"

	errorsentinel "bisonai.com/orakl/node/pkg/error"
)

// Validate checks a whole bundle (before offchain entries are dropped): not
// empty, every entry named, no name twice. The error wraps ErrInvalidConfigBundle.
// Shared by the node, DAL startup and every reload, so they refuse the same bundles.
func Validate[T any](entries []T, name func(T) string) error {
	if len(entries) == 0 {
		return fmt.Errorf("%w: no entries", errorsentinel.ErrInvalidConfigBundle)
	}
	seen := make(map[string]struct{}, len(entries))
	for i, e := range entries {
		n := name(e)
		if n == "" {
			return fmt.Errorf("%w: entry %d without name", errorsentinel.ErrInvalidConfigBundle, i)
		}
		if _, dup := seen[n]; dup {
			return fmt.Errorf("%w: duplicate entry %s", errorsentinel.ErrInvalidConfigBundle, n)
		}
		seen[n] = struct{}{}
	}
	return nil
}
