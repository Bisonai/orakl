package reporter

import (
	"context"
	"math"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/chain/helper"
	errorSentinel "bisonai.com/orakl/node/pkg/error"

	kaiacommon "github.com/kaiachain/kaia/common"
	"github.com/rs/zerolog/log"
)

// GetDeviatingAggregates returns the pairs whose latest value moved more than
// their threshold since the last submission; a pair missing from thresholds
// uses DEFAULT_DEVIATION_THRESHOLD.
func GetDeviatingAggregates(latestSubmittedData *sync.Map, latestData *sync.Map, thresholds map[string]float64) map[string]SubmissionData {
	deviatingSubmissionPairs := map[string]SubmissionData{}
	latestSubmittedData.Range(func(key, value any) bool {
		pair := key.(string)
		oldValue := value.(int64)
		newValue, ok := GetLatestData(latestData, pair)

		if !ok {
			log.Error().Str("Player", "Reporter").Msg("latest data not found during deviation check")
			return true
		}

		threshold, ok := thresholds[pair]
		if !ok {
			threshold = DEFAULT_DEVIATION_THRESHOLD
		}

		if ShouldReportDeviation(oldValue, newValue.Value, threshold) {
			deviatingSubmissionPairs[pair] = newValue
		}
		return true
	})

	return deviatingSubmissionPairs
}

func GetLatestData(latestDataMap *sync.Map, name string) (SubmissionData, bool) {
	rawLatestData, ok := latestDataMap.Load(name)
	if !ok {
		log.Debug().Str("Player", "Reporter").Msg("latest data not found during deviation check")
		return SubmissionData{}, false
	}
	convertedLatestData, latestDataOk := rawLatestData.(SubmissionData)
	if !latestDataOk {
		log.Error().Str("Player", "Reporter").Msg("latest data type assertion failed during deviation check")
		return SubmissionData{}, false
	}
	return convertedLatestData, true
}

func ShouldReportDeviation(oldValue int64, newValue int64, threshold float64) bool {
	denominator := math.Pow10(DECIMALS)
	oldValueInFLoat := float64(oldValue) / denominator
	newValueInFLoat := float64(newValue) / denominator

	if oldValue != 0 && newValue != 0 {
		deviationRange := oldValueInFLoat * threshold
		minimum := oldValueInFLoat - deviationRange
		maximum := oldValueInFLoat + deviationRange
		return newValueInFLoat < minimum || newValueInFLoat > maximum
	} else if oldValue == 0 && newValue != 0 {
		return newValueInFLoat > DEVIATION_ABSOLUTE_THRESHOLD
	} else {
		return false
	}
}

func ReadOnchainWhitelist(ctx context.Context, chainHelper *helper.ChainHelper, contractAddress string, contractFunction string) ([]kaiacommon.Address, error) {
	result, err := chainHelper.ReadContract(ctx, contractAddress, contractFunction)
	if err != nil {
		log.Error().Str("Player", "Reporter").Err(err).Msg("failed to read contract")
		return nil, err
	}

	rawResultSlice, ok := result.([]interface{})
	if !ok {
		log.Error().Str("Player", "Reporter").Msg("unexpected raw result type")
		return nil, errorSentinel.ErrReporterResultCastToInterfaceFail
	}

	arr, ok := rawResultSlice[0].([]kaiacommon.Address)
	if !ok {
		log.Error().Str("Player", "Reporter").Msg("unexpected raw result type")
		return nil, errorSentinel.ErrReporterResultCastToAddressFail
	}
	return arr, nil
}

func GetDeviationThreshold(submissionInterval time.Duration) float64 {
	if submissionInterval <= 15*time.Second {
		return MIN_DEVIATION_THRESHOLD
	} else if submissionInterval >= 60*time.Second {
		return MAX_DEVIATION_THRESHOLD
	} else {
		submissionIntervalSec := submissionInterval.Seconds()
		return MIN_DEVIATION_THRESHOLD - ((submissionIntervalSec-MIN_INTERVAL)/(MAX_INTERVAL-MIN_INTERVAL))*(MIN_DEVIATION_THRESHOLD-MAX_DEVIATION_THRESHOLD)
	}
}
