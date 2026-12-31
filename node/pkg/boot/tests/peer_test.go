//nolint:all
package tests

import (
	"context"
	"sync"
	"testing"

	adminTests "bisonai.com/orakl/node/pkg/admin/tests"
	"bisonai.com/orakl/node/pkg/boot"
	"bisonai.com/orakl/node/pkg/boot/peer"
	libp2pSetup "bisonai.com/orakl/node/pkg/libp2p/setup"
	libp2pUtils "bisonai.com/orakl/node/pkg/libp2p/utils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSync(t *testing.T) {
	ctx := context.Background()
	cleanup, testItems, err := setup(ctx, t)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer cleanup()

	mockHost1, err := libp2pSetup.NewHost(ctx, libp2pSetup.WithHolePunch())
	if err != nil {
		t.Fatalf("error making host: %v", err)
	}

	mockHost2, err := libp2pSetup.NewHost(ctx, libp2pSetup.WithHolePunch())
	if err != nil {
		t.Fatalf("error making host: %v", err)
	}

	url1, err := libp2pUtils.ExtractConnectionUrl(mockHost1)
	if err != nil {
		t.Fatalf("error extracting payload from host: %v", err)
	}
	url2, err := libp2pUtils.ExtractConnectionUrl(mockHost2)
	if err != nil {
		t.Fatalf("error extracting payload from host: %v", err)
	}

	mockPeer1 := peer.PeerInsertModel{
		Url: url1,
	}

	mockPeer2 := peer.PeerInsertModel{
		Url: url2,
	}

	syncResult, err := adminTests.PostRequest[[]peer.PeerModel](testItems.app, "/api/v1/peer/sync", mockPeer1)
	if err != nil {
		t.Fatalf("error syncing peer: %v", err)
	}

	assert.Equal(t, len(syncResult), 1, "expected to have one pre-existing peer")

	syncResult, err = adminTests.PostRequest[[]peer.PeerModel](testItems.app, "/api/v1/peer/sync", mockPeer2)
	if err != nil {
		t.Fatalf("error syncing peer: %v", err)
	}

	assert.Equal(t, len(syncResult), 2, "expected to have two pre-existing peers")

	// re-sync of a known peer is a no-op insert, still returns all peers
	syncResult, err = adminTests.PostRequest[[]peer.PeerModel](testItems.app, "/api/v1/peer/sync", mockPeer1)
	if err != nil {
		t.Fatalf("error re-syncing peer: %v", err)
	}

	assert.Equal(t, len(syncResult), 3, "expected to have three pre-existing peers")
}

// Of two nodes syncing at the same time, one must always get the other back.
func TestSyncConcurrent(t *testing.T) {
	ctx := context.Background()
	cleanup, testItems, err := setup(ctx, t)
	require.NoError(t, err)
	defer cleanup()

	var urls [2]string
	for i := range urls {
		h, err := libp2pSetup.NewHost(ctx)
		require.NoError(t, err)
		defer h.Close()
		urls[i], err = libp2pUtils.ExtractConnectionUrl(h)
		require.NoError(t, err)
	}

	for round := range 200 {
		peers, err := testItems.store.List(ctx)
		require.NoError(t, err)
		for _, p := range peers {
			_, err = testItems.store.DeleteByID(ctx, p.ID)
			require.NoError(t, err)
		}

		var results [2][]peer.PeerModel
		var errs [2]error
		var wg sync.WaitGroup
		for i := range urls {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = adminTests.PostRequest[[]peer.PeerModel](testItems.app, "/api/v1/peer/sync", peer.PeerInsertModel{Url: urls[i]})
			}()
		}
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		// exactly one: the first to register knows nobody
		require.Len(t, append(results[0], results[1]...), 1, "round %d", round)
	}
}

func TestRefresh(t *testing.T) {
	ctx := context.Background()
	cleanup, testItems, err := setup(ctx, t)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer cleanup()

	h, err := libp2pSetup.NewHost(ctx, libp2pSetup.WithHolePunch()) // ephemeral port: a fixed one can collide with concurrent test runs
	if err != nil {
		t.Fatalf("error making host: %v", err)
	}
	// closed explicitly below; cleanup covers FailNow paths (Close is idempotent)
	t.Cleanup(func() { _ = h.Close() })

	url, err := libp2pUtils.ExtractConnectionUrl(h)
	if err != nil {
		t.Fatalf("error extracting payload from host: %v", err)
	}

	res, _, err := testItems.store.Insert(ctx, url)
	if err != nil {
		t.Fatalf("error inserting peer: %v", err)
	}

	readResultBefore, err := testItems.store.List(ctx)
	if err != nil {
		t.Fatalf("error getting peers before: %v", err)
	}

	assert.Equal(t, res.Url, url, "expected to have the same url")

	bootHost, err := libp2pSetup.NewHost(ctx)
	if err != nil {
		t.Fatalf("error making host: %v", err)
	}
	defer bootHost.Close()
	refresher := boot.NewRefresher(bootHost, testItems.store)

	err = refresher.RefreshJob(ctx)
	if err != nil {
		t.Fatalf("error refreshing peers: %v", err)
	}

	readResultAfter, err := testItems.store.List(ctx)
	if err != nil {
		t.Fatalf("error getting peers after: %v", err)
	}

	// the unreachable sample peer is removed, the live host h is kept
	require.Len(t, readResultBefore, 2, "expected sample peer and h before refresh")
	require.Len(t, readResultAfter, 1, "expected only the live peer to remain")
	assert.Equal(t, url, readResultAfter[0].Url, "expected the live peer to be kept")

	h.Close()

	err = refresher.RefreshJob(ctx)
	if err != nil {
		t.Fatalf("error refreshing peers: %v", err)
	}

	readResultFinal, err := testItems.store.List(ctx)
	if err != nil {
		t.Fatalf("error getting peers final: %v", err)
	}

	assert.Empty(t, readResultFinal, "expected the closed peer to be removed")
}
