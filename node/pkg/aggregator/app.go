package aggregator

import (
	"context"
	"os"
	"strconv"
	"time"

	"bisonai.com/orakl/node/pkg/bus"
	"bisonai.com/orakl/node/pkg/chain/helper"
	"bisonai.com/orakl/node/pkg/nodeconfig"
	"bisonai.com/orakl/node/pkg/nodestate"
	"bisonai.com/orakl/node/pkg/raft"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/rs/zerolog/log"
)

// New builds the aggregator app on the process-wide config store. state
// holds the signer keyring and latest rounds; it is required for the managed
// signer.
func New(bus *bus.MessageBus, h host.Host, ps *pubsub.PubSub, state *nodestate.Store) *App {
	var rounds *roundPersister
	if state != nil {
		rounds = newRoundPersister(state)
	}
	return &App{
		rounds:                rounds,
		Aggregators:           make(map[int32]*Aggregator),
		Bus:                   bus,
		Configs:               nodeconfig.Default(),
		Host:                  h,
		Pubsub:                ps,
		State:                 state,
		LatestLocalAggregates: NewLatestLocalAggregates(),
	}
}

func (a *App) Run(ctx context.Context) error {
	// Create the singleton Signer BEFORE subscribing to the bus, so a.Signer is assigned
	// single-threaded before any GET_SIGNER/RENEW_SIGNER handler goroutine can read it. This
	// closes both the double-create race and the plain-field data race on a.Signer (issue #2516).
	if err := a.ensureSigner(ctx); err != nil {
		log.Error().Err(err).Str("Player", "Aggregator").Msg("failed to initialize signer")
		return err
	}

	if a.rounds != nil {
		go a.rounds.run(ctx)
	}

	// held until everything is started, see handleMessage
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	a.subscribe(ctx)

	configs, err := a.getConfigs(ctx)
	if err != nil {
		log.Error().Err(err).Str("Player", "Aggregator").Msg("failed to get configs")
		return err
	}

	err = a.setAggregators(ctx, a.Host, a.Pubsub, configs)
	if err != nil {
		log.Error().Err(err).Str("Player", "Aggregator").Msg("failed to set aggregators")
		return err
	}
	err = a.startAllAggregators(ctx)
	if err != nil {
		log.Error().Err(err).Str("Player", "Aggregator").Msg("failed to start aggregators")
		return err
	}

	return nil
}

// FlushRounds writes rounds not yet persisted (e.g. before shutdown). Safe to
// call concurrently with Run.
func (a *App) FlushRounds(ctx context.Context) error {
	return a.rounds.Flush(ctx)
}

func (a *App) setAggregators(ctx context.Context, h host.Host, ps *pubsub.PubSub, configs []Config) error {
	err := a.clearAggregators()
	if err != nil {
		log.Error().Str("Player", "Aggregator").Err(err).Msg("failed to clear aggregators in setAggregators method")
		return err
	}

	syncGlobalAggregateMetrics(configs)
	a.LatestLocalAggregates.Retain(configs)
	return a.initializeLoadedAggregators(ctx, configs, h, ps)
}

func (a *App) clearAggregators() error {
	if a.Aggregators == nil {
		return nil
	}
	for _, aggregator := range a.Aggregators {
		if aggregator.isRunning {
			err := a.stopAggregator(aggregator)
			if err != nil {
				log.Error().Str("Player", "Aggregator").Err(err).Msgf("Failed to stop aggregator with ID: %d", aggregator.ID)
				return err
			}
		}
	}
	// aggregators are discarded here, so release their topics; a refresh
	// joins the same topic names again
	for _, aggregator := range a.Aggregators {
		if err := aggregator.Raft.Topic.Close(); err != nil {
			log.Warn().Str("Player", "Aggregator").Err(err).Msgf("Failed to close topic of aggregator with ID: %d", aggregator.ID)
		}
	}
	a.Aggregators = make(map[int32]*Aggregator)
	a.rafts.Clear()
	return nil
}

// ensureSigner builds the singleton Signer exactly once. It is called from Run (before the bus
// subscription starts, so the write is single-threaded and happens-before any handler read) and
// again from initializeLoadedAggregators, where it is a no-op because a.Signer is already set.
func (a *App) ensureSigner(ctx context.Context) error {
	if a.Signer != nil {
		return nil
	}

	signerOptions := []helper.SignerOption{helper.WithSignerStore(a.State)}
	if raw := os.Getenv("SIGNER_RENEW_INTERVAL"); raw != "" {
		if duration, err := time.ParseDuration(raw); err == nil {
			signerOptions = append(signerOptions, helper.WithRenewInterval(duration))
		}
	}
	if raw := os.Getenv("SIGNER_RENEW_THRESHOLD"); raw != "" {
		if threshold, err := time.ParseDuration(raw); err == nil {
			signerOptions = append(signerOptions, helper.WithRenewThreshold(threshold))
		}
	}

	signer, err := helper.NewSigner(ctx, signerOptions...)
	if err != nil {
		return err
	}
	a.Signer = signer
	return nil
}

func (a *App) initializeLoadedAggregators(ctx context.Context, loadedConfigs []Config, h host.Host, ps *pubsub.PubSub) error {
	// The Signer is a singleton for the app lifetime (created in Run before the bus starts). Reuse
	// it here; never build a second one on config refresh (a second reconcile goroutine rotating
	// the same on-chain oracle was a root cause of issue #2516).
	if err := a.ensureSigner(ctx); err != nil {
		return err
	}

	for _, config := range loadedConfigs {
		if a.Aggregators[config.ID] != nil {
			continue
		}

		topicString := config.Name + "-global-aggregator-topic-" + strconv.Itoa(int(config.AggregateInterval))
		tmpNode, err := NewAggregator(h, ps, topicString, config, a.Signer, a.LatestLocalAggregates, a.rounds)
		if err != nil {
			return err
		}
		tmpNode.onSubmission = a.OnSubmission
		tmpNode.Raft.CanLead = a.CanLead
		if a.ConfigureAggregator != nil {
			a.ConfigureAggregator(tmpNode)
		}
		a.Aggregators[config.ID] = tmpNode
		a.rafts.Store(config.Name, tmpNode.Raft)
	}
	return nil
}

// Leads reports whether this node leads feed now: its Raft holds the leader
// role (lock-free, Raft.IsLeader). Feed names are unique (nodeconfig). A
// stopped aggregator leads nothing once its Run has returned (it resigns on
// the way out). Safe to call concurrently with Run.
func (a *App) Leads(feed string) bool {
	rf, ok := a.rafts.Load(feed)
	return ok && rf.(*raft.Raft).IsLeader()
}

func (a *App) getConfigs(ctx context.Context) ([]Config, error) {
	return a.Configs.Configs(), nil
}

func (a *App) startAggregator(ctx context.Context, aggregator *Aggregator) error {
	if aggregator == nil {
		return errorSentinel.ErrAggregatorNotFound
	}

	log.Debug().Str("Player", "Aggregator").Str("name", aggregator.Name).Msg("starting aggregator")
	if aggregator.isRunning {
		log.Debug().Str("Player", "Aggregator").Str("name", aggregator.Name).Msg("aggregator already running")
		return nil
	}

	if !a.runs.start() {
		return errorSentinel.ErrAggregatorShuttingDown
	}
	nodeCtx, cancel := context.WithCancel(ctx)
	aggregator.nodeCtx = nodeCtx
	aggregator.nodeCancel = cancel
	aggregator.isRunning = true
	done := make(chan struct{})
	aggregator.done = done

	go func() {
		defer a.runs.stop()
		defer close(done)
		aggregator.Run(nodeCtx)
	}()
	log.Info().Str("Player", "Aggregator").Str("name", aggregator.Name).Msg("Aggregator started successfully")
	return nil
}

func (a *App) startAggregatorById(ctx context.Context, id int32) error {
	aggregator, ok := a.Aggregators[id]
	if !ok {
		return errorSentinel.ErrAggregatorNotFound
	}
	return a.startAggregator(ctx, aggregator)
}

func (a *App) startAllAggregators(ctx context.Context) error {
	cnt := 0
	for _, aggregator := range a.Aggregators {
		err := a.startAggregator(ctx, aggregator)
		if err != nil {
			log.Error().Str("Player", "Aggregator").Err(err).Str("name", aggregator.Name).Msg("failed to start aggregator")
			return err
		}
		cnt++
		log.Info().Int("cnt", cnt).Msg("aggregator started successfully")
	}
	return nil
}

func (a *App) stopAggregator(aggregator *Aggregator) error {
	log.Debug().Str("Player", "Aggregator").Str("name", aggregator.Name).Msg("stopping aggregator")
	if !aggregator.isRunning {
		log.Debug().Str("Player", "Aggregator").Str("name", aggregator.Name).Msg("aggregator already stopped")
		return nil
	}
	if aggregator.nodeCancel == nil {
		return errorSentinel.ErrAggregatorCancelNotFound
	}
	aggregator.nodeCancel()
	aggregator.isRunning = false
	// wait for Run to return so its topic subscription is released
	if aggregator.done != nil {
		<-aggregator.done
	}
	return nil
}

func (a *App) stopAggregatorById(id int32) error {
	aggregator, ok := a.Aggregators[id]
	if !ok {
		return errorSentinel.ErrAggregatorNotFound
	}
	return a.stopAggregator(aggregator)
}

func (a *App) stopAllAggregators() error {
	for _, aggregator := range a.Aggregators {
		err := a.stopAggregator(aggregator)
		if err != nil {
			log.Error().Str("Player", "Aggregator").Err(err).Str("name", aggregator.Name).Msg("failed to stop aggregator")
			return err
		}
	}
	return nil
}

func (a *App) subscribe(ctx context.Context) {
	log.Debug().Str("Player", "Aggregator").Msg("subscribing to aggregator topics")
	channel := a.Bus.Subscribe(bus.AGGREGATOR)
	go func() {
		log.Debug().Str("Player", "Aggregator").Msg("starting aggregator subscription goroutine")
		for {
			select {
			case msg := <-channel:
				log.Debug().
					Str("Player", "Aggregator").
					Str("from", msg.From).
					Str("to", msg.To).
					Str("command", msg.Content.Command).
					Msg("fetcher received bus message")
				go a.handleMessage(ctx, msg)
			case <-ctx.Done():
				log.Debug().Str("Player", "Aggregator").Msg("stopping aggregator subscription goroutine")
				return
			}
		}
	}()
}

func (a *App) renewSigner(ctx context.Context) error {
	return a.Signer.CheckAndUpdateSignerPK(ctx)
}

func (a *App) handleMessage(ctx context.Context, msg bus.Message) {
	// TODO: Consider refactoring the handleMessage method to improve its structure and readability. Using a switch-case with many cases can be simplified by mapping commands to handler functions.

	// expected messages
	// from admin: control related messages, activate and deactivate aggregator

	if msg.To != bus.AGGREGATOR {
		log.Debug().Str("Player", "Aggregator").Msg("message not for aggregator")
		return
	}

	if msg.From != bus.ADMIN && msg.From != bus.FETCHER {
		bus.HandleMessageError(errorSentinel.ErrBusNonAdmin, msg, "aggregator received message from non-admin")
		return
	}

	switch msg.Content.Command {
	case bus.ACTIVATE_AGGREGATOR, bus.DEACTIVATE_AGGREGATOR, bus.START_AGGREGATOR_APP, bus.STOP_AGGREGATOR_APP,
		bus.REFRESH_AGGREGATOR_APP, bus.UPDATE_AGGREGATOR_APP:
		if !a.lifecycleMu.TryLock() {
			bus.HandleMessageError(errorSentinel.ErrAggregatorLifecycleInProgress, msg, "rejected aggregator command: "+msg.Content.Command)
			return
		}
		// reply only after unlocking, so that the caller's next command is not
		// rejected and an absent reader can't pin lifecycleMu
		reply := msg.Response
		buffered := make(chan bus.MessageResponse, 1)
		msg.Response = buffered
		defer func() {
			a.lifecycleMu.Unlock()
			select {
			case resp := <-buffered:
				reply <- resp
			default:
			}
		}()
	}

	switch msg.Content.Command {
	case bus.ACTIVATE_AGGREGATOR:
		log.Debug().Str("Player", "Aggregator").Msg("activate aggregator msg received")
		aggregatorId, err := bus.ParseInt32MsgParam(msg, "id")
		if err != nil {
			bus.HandleMessageError(err, msg, "failed to parse aggregatorId")
			return
		}

		log.Debug().Str("Player", "Aggregator").Int32("aggregatorId", aggregatorId).Msg("activating aggregator")
		err = a.startAggregatorById(ctx, aggregatorId)
		if err != nil {
			bus.HandleMessageError(err, msg, "failed to start aggregator")
			return
		}
		log.Debug().Str("Player", "Aggregator").Msg("sending success response for activate aggregator")
		msg.Response <- bus.MessageResponse{Success: true}
	case bus.DEACTIVATE_AGGREGATOR:
		log.Debug().Str("Player", "Aggregator").Msg("deactivate aggregator msg received")
		aggregatorId, err := bus.ParseInt32MsgParam(msg, "id")
		if err != nil {
			bus.HandleMessageError(err, msg, "failed to parse aggregatorId")
			return
		}

		log.Debug().Str("Player", "Aggregator").Int32("aggregatorId", aggregatorId).Msg("deactivating aggregator")
		err = a.stopAggregatorById(aggregatorId)
		if err != nil {
			bus.HandleMessageError(err, msg, "failed to stop aggregator")
			return
		}
		msg.Response <- bus.MessageResponse{Success: true}
	case bus.REFRESH_AGGREGATOR_APP:
		log.Debug().Str("Player", "Aggregator").Msg("refresh aggregator msg received")
		if err := a.refresh(ctx); err != nil {
			bus.HandleMessageError(err, msg, "failed to refresh aggregators")
			return
		}
		msg.Response <- bus.MessageResponse{Success: true}
	case bus.UPDATE_AGGREGATOR_APP:
		summary, err := a.update(ctx)
		if err != nil {
			bus.HandleMessageError(err, msg, "failed to update aggregators")
			return
		}
		log.Info().Str("Player", "Aggregator").Str("changes", summary).Msg("aggregator updated")
		msg.Response <- bus.MessageResponse{Success: true, Args: map[string]any{"summary": summary}}
	case bus.STOP_AGGREGATOR_APP:
		log.Debug().Str("Player", "Aggregator").Msg("stop aggregator msg received")
		err := a.stopAllAggregators()
		if err != nil {
			bus.HandleMessageError(err, msg, "failed to stop all aggregators")
			return
		}
		msg.Response <- bus.MessageResponse{Success: true}
	case bus.START_AGGREGATOR_APP:
		log.Debug().Str("Player", "Aggregator").Msg("start aggregator msg received")
		err := a.startAllAggregators(ctx)
		if err != nil {
			bus.HandleMessageError(err, msg, "failed to start all aggregators")
			return
		}
		msg.Response <- bus.MessageResponse{Success: true}
	case bus.RENEW_SIGNER:
		log.Debug().Str("Player", "Aggregator").Msg("refresh signer msg received")
		if a.Signer == nil {
			bus.HandleMessageError(errorSentinel.ErrChainSignerPKNotFound, msg, "signer not initialized")
			return
		}
		err := a.renewSigner(ctx)
		if err != nil {
			bus.HandleMessageError(err, msg, "failed to refresh signer")
			return
		}
		msg.Response <- bus.MessageResponse{Success: true}
	case bus.GET_SIGNER:
		if a.Signer == nil {
			bus.HandleMessageError(errorSentinel.ErrChainSignerPKNotFound, msg, "signer not initialized")
			return
		}
		status := a.Signer.Status()
		msg.Response <- bus.MessageResponse{Success: true, Args: map[string]any{
			"signer":    status.ActiveSigner,
			"usable":    status.Usable,
			"rotating":  status.Rotating,
			"expiresAt": status.ExpiresAt,
		}}
	case bus.STREAM_LOCAL_AGGREGATE:

		localAggregate := msg.Content.Args["value"].(*LocalAggregate)
		log.Debug().Any("bus local aggregate", localAggregate).Msg("local aggregate received")
		a.LatestLocalAggregates.Store(localAggregate.ConfigID, localAggregate)

	default:
		bus.HandleMessageError(errorSentinel.ErrBusUnknownCommand, msg, "aggregator received unknown command")
		return
	}
}
