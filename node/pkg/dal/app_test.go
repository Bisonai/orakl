package dal

import (
	"testing"

	"bisonai.com/orakl/node/pkg/utils/configfetch"
	"github.com/stretchr/testify/assert"
)

// TestBaseOraklConfigUrl verifies the config-bundle URL resolves to the
// chain-renamed `_feeds.json` form for the mainnet/kairos chain values.
func TestBaseOraklConfigUrl(t *testing.T) {
	t.Setenv("CONFIG_GITHUB_REF", "")
	assert.Equal(t, "https://api.github.com/repos/Bisonai/orakl-config/contents/mainnet_feeds.json?ref=master", configfetch.URL(configfetch.FeedsPath("mainnet")))
	assert.Equal(t, "https://api.github.com/repos/Bisonai/orakl-config/contents/kairos_feeds.json?ref=master", configfetch.URL(configfetch.FeedsPath("kairos")))
}
