package configfetch

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testEntry struct {
	Name     string `json:"name"`
	Offchain bool   `json:"offchain"`
}

func (e testEntry) IsOffchain() bool { return e.Offchain }

func TestOnchainDropsOffchainEntries(t *testing.T) {
	var entries []testEntry
	require.NoError(t, json.Unmarshal([]byte(`[
		{"name":"A-B"},
		{"name":"C-D","offchain":true},
		{"name":"E-F","offchain":false}
	]`), &entries))

	assert.Equal(t, []testEntry{{Name: "A-B"}, {Name: "E-F"}}, Onchain(entries))
	assert.Len(t, entries, 3, "input not modified")
	assert.Empty(t, Onchain([]testEntry{{Name: "A-B", Offchain: true}}))
	assert.Empty(t, Onchain[testEntry](nil))
}
