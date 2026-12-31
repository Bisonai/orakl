package boot

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	"bisonai.com/orakl/node/pkg/boot/peer"
	"bisonai.com/orakl/node/pkg/boot/utils"
	"bisonai.com/orakl/node/pkg/boot/utils/peerstore"
	libp2pSetup "bisonai.com/orakl/node/pkg/libp2p/setup"
	"bisonai.com/orakl/node/pkg/utils/buildinfo"
	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog/log"
)

// shutdownTimeout bounds the wait for open requests; it must leave time to
// close the store and host within the usual 30 s between SIGTERM and SIGKILL.
const shutdownTimeout = 10 * time.Second // above the sync timeout in pkg/boot/peer

// Run serves the boot API until ctx is done, then shuts down and returns nil.
func Run(ctx context.Context) error {
	log.Debug().Msg("Starting boot server")

	h, err := libp2pSetup.NewHost(ctx)
	if err != nil {
		log.Error().Err(err).Msg("Failed to make host")
		return err
	}
	// closed last: the store must be closed even if this is slow
	defer func() {
		if closeErr := h.Close(); closeErr != nil {
			log.Error().Err(closeErr).Msg("Failed to close host")
		}
	}()

	// a missing file is created empty: nodes re-register through /peer/sync
	store, err := peerstore.OpenFromEnv(ctx, false)
	if err != nil {
		log.Error().Err(err).Msg("Failed to open peer store")
		return err
	}
	defer func() {
		if closeErr := store.Close(); closeErr != nil {
			log.Error().Err(closeErr).Msg("Failed to close peer store")
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	app, err := utils.Setup(ctx, &h, store)
	if err != nil {
		log.Error().Err(err).Msg("Failed to setup boot server")
		return err
	}

	v1 := app.Group("/api/v1")
	v1.Get("/", func(c *fiber.Ctx) error {
		return c.SendString(buildinfo.Root("Orakl Node Boot API"))
	})
	v1.Get("/version", buildinfo.FiberHandler)
	peer.Routes(v1, store)

	port := os.Getenv("BOOT_API_PORT")
	if port == "" {
		port = "8089"
	}

	refresher := NewRefresher(h, store)
	refreshTicker := time.NewTicker(REFRESH_INTERVAL)
	refreshDone := make(chan struct{})
	// on return: stop the refresh loop and wait for it, before store.Close (defers run LIFO)
	defer func() {
		cancel()
		<-refreshDone
	}()
	go func() {
		defer close(refreshDone)
		for {
			select {
			case <-refreshTicker.C:
				refreshErr := refresher.RefreshJob(ctx)
				if refreshErr != nil && ctx.Err() == nil { // not when cut by a shutdown
					log.Error().Err(refreshErr).Msg("Failed to refresh peers")
				}
			case <-ctx.Done():
				log.Debug().Msg("context cancelled")
				refreshTicker.Stop()
				return
			}
		}
	}()

	ln, err := net.Listen(app.Config().Network, fmt.Sprintf(":%s", port))
	if err != nil {
		log.Error().Err(err).Msg("Failed to start boot server")
		return err
	}
	// Shutdown misses a listener that isn't served yet; closing it here too
	// ends app.Listener in that case
	defer func() { _ = ln.Close() }()

	serveErr := make(chan error, 1)
	go func() { serveErr <- app.Listener(ln) }()

	select {
	case err = <-serveErr:
		log.Error().Err(err).Msg("Boot server stopped")
		return err
	case <-ctx.Done():
	}

	log.Info().Msg("Shutting down boot server")
	if err = app.ShutdownWithTimeout(shutdownTimeout); err != nil {
		// not fatal: the rest still has to be closed
		log.Error().Err(err).Msg("Failed to shutdown boot server")
	}
	return nil
}
