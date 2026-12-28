package reporter

import (
	"math/big"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/chain/utils"
	"github.com/stretchr/testify/assert"
)

// Submissions use a fixed gas limit, no estimate: a full batch must fit it.
// Raising MAX_REPORT_BATCH_SIZE needs a new measurement or a higher limit.
// So does a contract change or more required signatures per price, which this
// test can't notice: no estimate raises the limit for them anymore.
func TestFullBatchFitsGasLimit(t *testing.T) {
	const (
		// most gas seen onchain for a batch of 50 pairs: ~4.07M
		measuredGasPerPair = 4_070_000 / 50
		marginPercent      = 125
	)
	assert.LessOrEqual(t, uint64(MAX_REPORT_BATCH_SIZE*measuredGasPerPair*marginPercent/100), utils.DEFAULT_GAS_LIMIT)
}

func TestOldestTime(t *testing.T) {
	assert.Equal(t, time.UnixMilli(1000), oldestTime([]*big.Int{big.NewInt(3000), big.NewInt(1000), big.NewInt(2000)}))
}
