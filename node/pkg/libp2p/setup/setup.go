package setup

import (
	"context"
	"errors"
	"os"
	"time"

	"bisonai.com/orakl/node/pkg/libp2p/utils"
	"bisonai.com/orakl/node/pkg/utils/request"
	"bisonai.com/orakl/node/pkg/utils/retrier"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"golang.org/x/sync/errgroup"
)

type BootPeerModel struct {
	ID  int64  `db:"id" json:"id"`
	Url string `db:"url" json:"url"`
}

func ConnectThroughBootApi(ctx context.Context, h host.Host) error {
	_, err := SyncThroughBootApi(ctx, h)
	return err
}

// SyncOption changes SyncThroughBootApi.
type SyncOption func(*syncConfig)

type syncConfig struct {
	mayDial      func(peer.ID) bool
	dialAttempts int
}

const (
	defaultDialAttempts = 5
	// peers dialed at once by one sync
	maxParallelDials = 16
)

// WithDialFilter makes the sync dial only listed peers mayDial allows; the
// others are still returned as known.
func WithDialFilter(mayDial func(peer.ID) bool) SyncOption {
	return func(c *syncConfig) { c.mayDial = mayDial }
}

// WithSingleDialAttempt makes the sync dial each peer once, for callers that
// retry the whole sync: retrying a dead peer inside it would only delay the
// next look at the boot API list.
func WithSingleDialAttempt() SyncOption {
	return func(c *syncConfig) { c.dialAttempts = 1 }
}

// SyncThroughBootApi registers h with the boot API, dials the peers it returns
// and returns their IDs (the peers reachable through the boot API).
func SyncThroughBootApi(ctx context.Context, h host.Host, opts ...SyncOption) ([]peer.ID, error) {
	cfg := syncConfig{dialAttempts: defaultDialAttempts}
	for _, opt := range opts {
		opt(&cfg)
	}
	url, err := utils.ExtractConnectionUrl(h)
	if err != nil {
		return nil, err
	}

	externalIp := os.Getenv("HOST_IP")
	if externalIp != "" {
		url, err = utils.ReplaceIpFromUrl(url, externalIp)
		if err != nil {
			log.Error().Err(err).Msg("failed to replace ip")
			return nil, err
		}
	}

	apiEndpoint := os.Getenv("BOOT_API_URL")
	if apiEndpoint == "" {
		log.Info().Msg("boot api endpoint not set, using default url: http://localhost:8089")
		apiEndpoint = "http://localhost:8089"
	}

	log.Info().Str("url", url).Str("api_endpoint", apiEndpoint).Msg("connecting to boot API")

	dbPeers, err := request.Request[[]BootPeerModel](request.WithEndpoint(apiEndpoint+"/api/v1/peer/sync"), request.WithMethod("POST"), request.WithContext(ctx), request.WithBody(map[string]any{
		"url": url,
	}))
	if err != nil {
		log.Error().Err(err).Msg("Error connecting to boot API")
		return nil, err
	}

	known := make([]peer.ID, 0, len(dbPeers))
	dials := make([]*peer.AddrInfo, 0, len(dbPeers))
	byID := make(map[peer.ID]*peer.AddrInfo, len(dbPeers))
	for _, dbPeer := range dbPeers {
		info, err := utils.ConnectionUrl2AddrInfo(dbPeer.Url)
		if err != nil {
			log.Error().Err(err).Msg("error parsing peer url: " + dbPeer.Url)
			continue
		}
		known = append(known, info.ID)
		if info.ID == h.ID() {
			continue
		}
		if listed, ok := byID[info.ID]; ok { // one dial per peer
			listed.Addrs = append(listed.Addrs, info.Addrs...)
			continue
		}
		byID[info.ID] = info
		dials = append(dials, info)
	}

	// in parallel: a dead entry (e.g. the old ID of a restarted node) must not
	// delay a live one
	var g errgroup.Group
	g.SetLimit(maxParallelDials)
	for _, info := range dials {
		g.Go(func() error {
			dialPeer(ctx, h, *info, cfg)
			return nil
		})
	}
	_ = g.Wait()

	return known, nil
}

// dialPeer connects h to a listed peer unless it is connected or cfg.mayDial
// refuses it. A Limited (relayed) connection is dialed for a direct one.
func dialPeer(ctx context.Context, h host.Host, info peer.AddrInfo, cfg syncConfig) {
	if h.Network().Connectedness(info.ID) == network.Connected {
		return
	}
	if cfg.mayDial != nil && !cfg.mayDial(info.ID) {
		return
	}
	err := retrier.RetryContext(ctx, func() error {
		return h.Connect(ctx, info) // no dial if connected meanwhile
	}, cfg.dialAttempts, 1*time.Second, 5*time.Second)
	if err != nil {
		level := zerolog.ErrorLevel
		if onlyDialBackoff(err) {
			level = zerolog.DebugLevel // nothing was dialed
		}
		log.WithLevel(level).Err(err).Str("peer", info.ID.String()).Any("addrs", info.Addrs).Msg("error connecting to peer")
	}
}

// onlyDialBackoff reports whether libp2p dialed no address because each failed
// recently. errors.Is(err, swarm.ErrDialBackoff) alone also holds if another
// address was dialed and failed.
func onlyDialBackoff(err error) bool {
	var dialErr *swarm.DialError
	if !errors.As(err, &dialErr) || len(dialErr.DialErrors) == 0 || dialErr.Skipped > 0 {
		return false
	}
	for _, addrErr := range dialErr.DialErrors {
		if !errors.Is(addrErr.Cause, swarm.ErrDialBackoff) {
			return false
		}
	}
	return true
}
