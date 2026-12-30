package bybit

import (
	"fmt"
	"time"

	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
)

func ResponseToFeedData(data Response, feedMap map[string][]int32) ([]*common.FeedData, error) {
	ids, exists := feedMap[data.Data.Symbol]
	if !exists {
		return nil, fmt.Errorf("feed not found")
	}

	if data.Timestamp == nil {
		return nil, fmt.Errorf("missing timestamp for %s", data.Data.Symbol)
	}
	timestamp := time.UnixMilli(*data.Timestamp)
	value, err := common.PriceStringToFloat64(data.Data.Price)
	if err != nil {
		return nil, err
	}

	volume, err := common.VolumeStringToFloat64(data.Data.Volume)
	if err != nil {
		return nil, err
	}

	result := []*common.FeedData{}
	for _, id := range ids {
		feedData := new(common.FeedData)
		feedData.FeedID = id
		feedData.Value = value
		feedData.Timestamp = &timestamp
		feedData.Volume = volume

		result = append(result, feedData)
	}

	return result, nil
}
