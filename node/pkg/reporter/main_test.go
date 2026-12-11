//nolint:all
package reporter

import (
	"fmt"
	"os"
	"testing"

	"net/http"

	"bisonai.com/orakl/node/pkg/db"
	"bisonai.com/orakl/node/pkg/testutil/testenv"
	"bisonai.com/orakl/node/pkg/utils/configfetch/configfetchtest"
	"github.com/rs/zerolog"
)

// testConfigsFixture mirrors the shape of a real <chain>_configs.json entry
// (name, intervals, feeds) but is served locally so the reporter test suite is
// self-contained. The reporter only reads name/submitInterval; the extra fields
// document the real shape and are ignored on unmarshal.
const testConfigsFixture = `[
	{
		"id": 1,
		"name": "test-aggregate",
		"fetchInterval": 2000,
		"aggregateInterval": 3000,
		"submitInterval": 15000,
		"feeds": [
			{"name": "test-feed-0", "definition": {"url": "https://example.com/0"}}
		]
	},
	{
		"id": 2,
		"name": "test-aggregate-2",
		"fetchInterval": 2000,
		"aggregateInterval": 3000,
		"submitInterval": 15000,
		"feeds": [
			{"name": "test-feed-1", "definition": {"url": "https://example.com/1"}}
		]
	}
]`

func TestMain(m *testing.M) {
	zerolog.SetGlobalLevel(zerolog.InfoLevel)

	// Serve the config bundle locally so the reporter tests never hit the
	// network. The handler is path-agnostic, so it keeps working across the
	// _configs.json -> _feeds.json rename (#2587).
	restoreConfig, err := configfetchtest.Install(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(testConfigsFixture))
	}))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	stopRedis, err := testenv.StartRedis()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	code := m.Run()

	db.CloseRedis()
	stopRedis()
	restoreConfig()
	os.Exit(code)
}
