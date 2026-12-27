package pancakeswap

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
)

func TestNullDefinition(t *testing.T) {
	f := New().(*PancakeswapFetcher)
	feed := common.Feed{Definition: json.RawMessage("null")}

	assert.NotPanics(t, func() {
		_, err := f.getInitialPrice(context.Background(), feed)
		assert.ErrorIs(t, err, errorSentinel.ErrFetcherInvalidDexFetcherDefinition)
		assert.ErrorIs(t, f.subscribeEvent(context.Background(), feed), errorSentinel.ErrFetcherInvalidDexFetcherDefinition)
	})
}
