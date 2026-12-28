package aggregator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
)

// refresh rebuilds and restarts every aggregator.
func (a *App) refresh(ctx context.Context) error {
	if err := a.stopAllAggregators(); err != nil {
		return err
	}
	configs, err := a.getConfigs(ctx)
	if err != nil {
		return err
	}
	if err := a.setAggregators(ctx, a.Host, a.Pubsub, configs); err != nil {
		return err
	}
	return a.startAllAggregators(ctx)
}

// update applies the config store to the running app and returns a summary for
// the admin response. An aggregator depends only on its pair's name and
// aggregate interval (its topic), so only pairs that were added, removed or got
// another interval are touched: all others keep their raft, and with it their
// leader. Deactivated aggregators stay deactivated. If none is running, all are
// refreshed instead, which starts them.
//
// It compares with what is loaded rather than with the previous config, so a
// pair that failed to start is retried by the next update.
func (a *App) update(ctx context.Context) (string, error) {
	if !a.anyRunning() {
		if err := a.refresh(ctx); err != nil {
			return "", err
		}
		return "was stopped: full refresh", nil
	}

	configs, err := a.getConfigs(ctx)
	if err != nil {
		return "", err
	}
	wanted := make(map[int32]Config, len(configs))
	for _, config := range configs {
		wanted[config.ID] = config
	}

	var restarted, removed []string
	for id, aggregator := range a.Aggregators {
		config, ok := wanted[id]
		if ok && config.AggregateInterval == aggregator.AggregateInterval {
			continue
		}
		if err := a.stopAggregator(aggregator); err != nil {
			return "", err
		}
		if err := aggregator.Raft.Topic.Close(); err != nil {
			log.Warn().Str("Player", "Aggregator").Err(err).Msgf("Failed to close topic of aggregator with ID: %d", id)
		}
		delete(a.Aggregators, id)
		a.rafts.Delete(aggregator.Name)
		if ok {
			restarted = append(restarted, aggregator.Name)
		} else {
			removed = append(removed, aggregator.Name)
		}
	}

	syncGlobalAggregateMetrics(configs)
	a.LatestLocalAggregates.Retain(configs)

	var missing []Config
	for _, config := range configs {
		if a.Aggregators[config.ID] == nil {
			missing = append(missing, config)
		}
	}
	// start what was built even if a later pair failed
	errs := []error{a.initializeLoadedAggregators(ctx, missing, a.Host, a.Pubsub)}
	var added []string
	for _, config := range missing {
		aggregator := a.Aggregators[config.ID]
		if aggregator == nil {
			continue
		}
		errs = append(errs, a.startAggregator(ctx, aggregator))
		if !slices.Contains(restarted, config.Name) {
			added = append(added, config.Name)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return "", err
	}

	var parts []string
	for _, group := range []struct {
		label string
		names []string
	}{
		{"added", added}, {"restarted", restarted}, {"removed", removed},
	} {
		if len(group.names) == 0 {
			continue
		}
		slices.Sort(group.names)
		parts = append(parts, fmt.Sprintf("%s: %s", group.label, strings.Join(group.names, ", ")))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("no changes, %d pairs kept", len(configs)), nil
	}
	parts = append(parts, fmt.Sprintf("kept: %d of %d pairs", len(configs)-len(missing), len(configs)))
	return strings.Join(parts, "; "), nil
}

func (a *App) anyRunning() bool {
	for _, aggregator := range a.Aggregators {
		if aggregator.isRunning {
			return true
		}
	}
	return false
}
