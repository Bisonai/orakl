package aggregator

import (
	"context"
	"testing"

	"bisonai.com/orakl/node/pkg/bus"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/nodeconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateKeepsUnchangedAggregators(t *testing.T) {
	ctx := context.Background()
	app, _ := newLifecycleTestApp(t, ctx)
	set := func(entries ...nodeconfig.Entry) {
		t.Helper()
		require.NoError(t, app.Configs.Set(entries))
	}
	set(sampleConfigEntry("a"), sampleConfigEntry("b"), sampleConfigEntry("c"), sampleConfigEntry("off"))
	require.NoError(t, app.refresh(ctx))
	ids := map[string]int32{}
	for _, config := range app.Configs.Configs() {
		ids[config.Name] = config.ID
	}
	before := map[string]*Aggregator{}
	for name, id := range ids {
		before[name] = app.Aggregators[id]
	}
	require.NoError(t, app.stopAggregatorById(ids["off"]))

	// a new source or setting that the aggregator doesn't use
	changed := sampleConfigEntry("a")
	freshness := 9999
	changed.FeedDataFreshness = &freshness
	changed.Feeds = []nodeconfig.FeedEntry{{Name: "s", Definition: []byte(`{}`)}}
	set(changed, sampleConfigEntry("b"), sampleConfigEntry("c"), sampleConfigEntry("off"))
	summary, err := app.update(ctx)
	require.NoError(t, err)
	assert.Equal(t, "no changes, 4 pairs kept", summary)

	interval := int32(400)
	b := sampleConfigEntry("b")
	b.AggregateInterval = &interval
	set(changed, b, sampleConfigEntry("off"), sampleConfigEntry("d"))
	summary, err = app.update(ctx)
	require.NoError(t, err)
	assert.Equal(t, "added: d; restarted: b; removed: c; kept: 2 of 4 pairs", summary)

	assert.Same(t, before["a"], app.Aggregators[ids["a"]])
	assert.True(t, before["a"].isRunning)
	assert.Same(t, before["off"], app.Aggregators[ids["off"]])
	assert.False(t, before["off"].isRunning, "a deactivated aggregator stays so")

	assert.False(t, before["b"].isRunning)
	restarted := app.Aggregators[ids["b"]]
	assert.True(t, restarted.isRunning)
	assert.Contains(t, restarted.Raft.Topic.String(), "b-global-aggregator-topic-400")
	assert.NoError(t, restarted.Raft.Topic.Publish(ctx, []byte("ping")))

	assert.False(t, before["c"].isRunning)
	assert.NotContains(t, app.Aggregators, ids["c"])
	_, ok := app.rafts.Load("c")
	assert.False(t, ok)
	_, ok = app.rafts.Load("d")
	assert.True(t, ok)

	// a pair that comes back can join its topic again
	set(changed, b, sampleConfigEntry("off"), sampleConfigEntry("c"))
	_, err = app.update(ctx)
	require.NoError(t, err)
	assert.True(t, app.Aggregators[ids["c"]].isRunning)
}

func TestUpdateKeepsDeactivatedWithNewInterval(t *testing.T) {
	ctx := context.Background()
	app, _ := newLifecycleTestApp(t, ctx)
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{sampleConfigEntry("on"), sampleConfigEntry("off")}))
	require.NoError(t, app.refresh(ctx))
	off := app.Configs.Configs()[1]
	require.Equal(t, "off", off.Name)
	require.NoError(t, app.stopAggregatorById(off.ID))

	interval := int32(400)
	entry := sampleConfigEntry("off")
	entry.AggregateInterval = &interval
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{sampleConfigEntry("on"), entry}))
	// a failed rebuild must not make the pair pass for a new one
	blocker, err := app.Pubsub.Join("off-global-aggregator-topic-400")
	require.NoError(t, err)
	_, err = app.update(ctx)
	require.ErrorContains(t, err, "off: ")
	require.NoError(t, blocker.Close())
	_, err = app.update(ctx)
	require.NoError(t, err)
	assert.Equal(t, interval, app.Aggregators[off.ID].AggregateInterval)
	assert.False(t, app.Aggregators[off.ID].isRunning)
	require.NoError(t, app.startAggregatorById(ctx, off.ID))
}

// A pair whose topic can't be joined must not keep the others down; a later
// update retries it.
func TestUpdateBuildsPairsIndependently(t *testing.T) {
	ctx := context.Background()
	app, _ := newLifecycleTestApp(t, ctx)
	require.NoError(t, app.refresh(ctx))
	blocker, err := app.Pubsub.Join("bad-global-aggregator-topic-5000")
	require.NoError(t, err)

	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{sampleConfigEntry("test_pair"), sampleConfigEntry("bad"), sampleConfigEntry("good")}))
	_, err = app.update(ctx)
	require.ErrorContains(t, err, "bad: ")
	configs := app.Configs.Configs()
	assert.Nil(t, app.Aggregators[configs[1].ID])
	assert.True(t, app.Aggregators[configs[2].ID].isRunning)

	require.NoError(t, blocker.Close())
	_, err = app.update(ctx)
	require.NoError(t, err)
	assert.True(t, app.Aggregators[configs[1].ID].isRunning)
}

func TestHandleMessageRejectsOverlappingCommand(t *testing.T) {
	app := &App{}
	app.lifecycleMu.Lock()
	defer app.lifecycleMu.Unlock()
	for _, command := range []string{bus.ACTIVATE_AGGREGATOR, bus.DEACTIVATE_AGGREGATOR, bus.START_AGGREGATOR_APP, bus.STOP_AGGREGATOR_APP, bus.REFRESH_AGGREGATOR_APP, bus.UPDATE_AGGREGATOR_APP} {
		msg := bus.Message{From: bus.ADMIN, To: bus.AGGREGATOR, Content: bus.MessageContent{Command: command}, Response: make(chan bus.MessageResponse, 1)}
		app.handleMessage(context.Background(), msg)
		resp := <-msg.Response
		assert.False(t, resp.Success, command)
		assert.Equal(t, errorSentinel.ErrAggregatorLifecycleInProgress.Error(), resp.Args["error"], command)
	}
}

func TestUpdateOfStoppedAggregatorsStartsThem(t *testing.T) {
	ctx := context.Background()
	app, id := newLifecycleTestApp(t, ctx)
	msg := bus.Message{From: bus.ADMIN, To: bus.AGGREGATOR, Content: bus.MessageContent{Command: bus.UPDATE_AGGREGATOR_APP}, Response: make(chan bus.MessageResponse, 1)}
	app.handleMessage(ctx, msg)
	resp := <-msg.Response
	assert.True(t, resp.Success)
	assert.Equal(t, "was stopped: full refresh", resp.Args["summary"])
	assert.True(t, app.Aggregators[id].isRunning)
}
