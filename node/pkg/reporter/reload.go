package reporter

import (
	"context"
	"errors"
	"maps"
	"sort"

	"bisonai.com/orakl/node/pkg/utils/configfetch"
	"github.com/rs/zerolog/log"
)

const defaultSubmitInterval = 5000

func submitInterval(c Config) int {
	if c.SubmitInterval != nil && *c.SubmitInterval > 0 {
		return *c.SubmitInterval
	}
	return defaultSubmitInterval
}

// validDeviationThreshold reports whether t is a usable ratio: 0 would submit
// on every tick, 1 and more would miss any fall.
func validDeviationThreshold(t float64) bool { return t > 0 && t < 1 }

func deviationThreshold(c Config) float64 {
	if c.DeviationThreshold != nil && validDeviationThreshold(*c.DeviationThreshold) {
		return *c.DeviationThreshold
	}
	return DEFAULT_DEVIATION_THRESHOLD
}

func deviationThresholds(configs []Config) map[string]float64 {
	out := make(map[string]float64, len(configs))
	for _, c := range configs {
		out[c.Name] = deviationThreshold(c)
	}
	return out
}

// pairSettings is what the reporter applies per pair; a change in any field
// makes a reload take effect.
type pairSettings struct {
	submitInterval     int // ms
	deviationThreshold float64
}

// settingsByPair maps each pair to its applied settings and logs invalid
// deviation thresholds.
func settingsByPair(configs []Config) map[string]pairSettings {
	out := make(map[string]pairSettings, len(configs))
	for _, c := range configs {
		if t := c.DeviationThreshold; t != nil && !validDeviationThreshold(*t) {
			log.Error().Str("Player", "Reporter").Str("pair", c.Name).Float64("deviationThreshold", *t).
				Msg("invalid deviation threshold, using default")
		}
		out[c.Name] = pairSettings{submitInterval: submitInterval(c), deviationThreshold: deviationThreshold(c)}
	}
	return out
}

// applyConfigs applies a reloaded bundle as a per-pair diff:
//   - an interval group that still exists gets its new pair list (used from its
//     next tick; a running job keeps its snapshot);
//   - a new interval gets a new reporter; an interval left without pairs is
//     stopped (its running job, if any, finishes; never cancelled mid-submit);
//   - the deviation reporter gets the full pair list and thresholds;
//   - removed pairs are dropped from the latest-data maps.
//
// Offchain configs are ignored, so marking a pair offchain removes it.
//
// All reporters keep sharing the one chain helper (nonce manager). Unchanged
// pairs and groups are not touched.
func (a *App) applyConfigs(ctx context.Context, configs []Config) error {
	configs = configfetch.Onchain(configs)
	if len(configs) == 0 {
		return errors.New("no onchain configs") // would stop every reporter
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	newPairs := settingsByPair(configs)
	if maps.Equal(newPairs, a.pairs) {
		return nil
	}

	var added, removed []string
	for name := range newPairs {
		if _, ok := a.pairs[name]; !ok {
			added = append(added, name)
		}
	}
	for name := range a.pairs {
		if _, ok := newPairs[name]; !ok {
			removed = append(removed, name)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)

	// create everything that can fail first, so an error changes nothing and
	// the bundle is retried on the next reload
	grouped := groupConfigsBySubmitIntervals(configs)
	created := map[int]*Reporter{}
	for interval, groupConfigs := range grouped {
		if _, ok := a.groups[interval]; ok {
			continue
		}
		r, err := a.newReporter(ctx, interval, groupConfigs, ReportJob)
		if err != nil {
			return err
		}
		created[interval] = r
	}

	// shrink/stop first, then grow, so a pair moving between intervals is
	// dropped by its old group before the new one picks it up
	for interval, r := range a.groups {
		groupConfigs, ok := grouped[interval]
		if !ok {
			r.Stop()
			delete(a.groups, interval)
			continue
		}
		r.SetPairs(configNames(groupConfigs))
	}
	for interval, r := range created {
		a.groups[interval] = r
		go r.Run(ctx)
	}

	a.deviation.setDeviationThresholds(deviationThresholds(configs))
	a.deviation.SetPairs(configNames(configs))

	for _, name := range removed {
		a.LatestDataMap.Delete(name)
		a.LatestSubmittedDataMap.Delete(name)
		a.local.leaders.Delete(name)
	}

	a.pairs = newPairs
	a.rebuildReporterList()

	log.Info().Str("Player", "Reporter").Strs("added", added).Strs("removed", removed).
		Int("pairs", len(newPairs)).Int("reporters", len(a.Reporters)).Msg("reporter config reloaded")
	return nil
}

func configNames(configs []Config) []string {
	out := make([]string, len(configs))
	for i, c := range configs {
		out[i] = c.Name
	}
	return out
}
