package setup

import (
	"context"
	"os"
	"time"

	"bisonai.com/orakl/node/pkg/libp2p/utils"
	"bisonai.com/orakl/node/pkg/utils/request"
	"bisonai.com/orakl/node/pkg/utils/retrier"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/rs/zerolog/log"
)

type BootPeerModel struct {
	ID  int64  `db:"id" json:"id"`
	Url string `db:"url" json:"url"`
}

func ConnectThroughBootApi(ctx context.Context, h host.Host) error {
	_, err := SyncThroughBootApi(ctx, h)
	return err
}

// SyncThroughBootApi registers h with the boot API, dials the peers it returns
// and returns their IDs (the peers reachable through the boot API).
// SyncOption changes SyncThroughBootApi.
type SyncOption func(*syncConfig)

type syncConfig struct {
	mayDial func(peer.ID) bool
}

// WithDialFilter makes the sync dial only listed peers mayDial allows; the
// others are still returned as known.
func WithDialFilter(mayDial func(peer.ID) bool) SyncOption {
	return func(c *syncConfig) { c.mayDial = mayDial }
}

func SyncThroughBootApi(ctx context.Context, h host.Host, opts ...SyncOption) ([]peer.ID, error) {
	var cfg syncConfig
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

	dbPeers, err := request.Request[[]BootPeerModel](request.WithEndpoint(apiEndpoint+"/api/v1/peer/sync"), request.WithMethod("POST"), request.WithBody(map[string]any{
		"url": url,
	}))
	if err != nil {
		log.Error().Err(err).Msg("Error connecting to boot API")
		return nil, err
	}

	known := make([]peer.ID, 0, len(dbPeers))
	for _, dbPeer := range dbPeers {
		info, err := utils.ConnectionUrl2AddrInfo(dbPeer.Url)
		if err != nil {
			log.Error().Err(err).Msg("error parsing peer url: " + dbPeer.Url)
			continue
		}
		known = append(known, info.ID)

		// a Limited (relayed) connection is dialed for a direct one
		if h.Network().Connectedness(info.ID) == network.Connected {
			continue
		}
		if cfg.mayDial != nil && !cfg.mayDial(info.ID) {
			continue
		}

		err = retrier.Retry(func() error {
			dialErr := h.Connect(ctx, *info)
			if dialErr != nil && dialErr.Error() == "failed to dial: dial to self attempted" {
				return nil
			}
			return dialErr
		}, 5, 1*time.Second, 5*time.Second)
		if err != nil {
			log.Error().Err(err).Msg("error connecting to peer: " + dbPeer.Url)
			continue
		}
	}

	return known, nil
}
