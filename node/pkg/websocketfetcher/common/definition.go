package common

import (
	"encoding/json"
	"fmt"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
)

// UnmarshalDexDefinition decodes a DEX feed definition.  Errors, including a
// JSON null definition (which would otherwise leave a nil pointer), wrap
// ErrFetcherInvalidDexFetcherDefinition.
func UnmarshalDexDefinition[T any](raw []byte) (*T, error) {
	var definition *T
	if err := json.Unmarshal(raw, &definition); err != nil {
		return nil, fmt.Errorf("%w: %w", errorSentinel.ErrFetcherInvalidDexFetcherDefinition, err)
	}
	if definition == nil {
		return nil, fmt.Errorf("%w: null definition", errorSentinel.ErrFetcherInvalidDexFetcherDefinition)
	}
	return definition, nil
}
