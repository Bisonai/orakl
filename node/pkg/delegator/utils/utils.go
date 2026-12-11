package utils

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"

	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/delegator/store"
	"bisonai.com/orakl/node/pkg/utils/crossorigin"
	"github.com/gofiber/fiber/v2"
	// aliased: the package name "recover" shadows the builtin, which
	// reloadFeePayer needs
	fiberrecover "github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/kaiachain/kaia/crypto"
	"github.com/rs/zerolog/log"
)

type AppConfig struct {
	// Store is the SQLite state in DELEGATOR_SQLITE_DIR.
	Store *store.Store
	App   *fiber.App
}

// FeePayerRetryInterval is how long to wait before re-reading the fee payer key
// after a load produced an unusable one.
const FeePayerRetryInterval = 60 * time.Second

// guards feePayer: the retry loop writes it from its own goroutine while every
// request reads it through the middleware.
var (
	feePayerMu sync.RWMutex
	feePayer   string
)

// indirected so tests can substitute a loader that panics, which is the only
// way to exercise the recover in reloadFeePayer.
var loadFeePayerFromOnePassword = LoadFeePayerFromOnePassword

func Setup(options ...string) (AppConfig, error) {
	var version string
	var appConfig AppConfig

	if len(options) > 0 {
		version = options[0]
	} else {
		version = "test"
	}

	// Postgres mode was removed (#2928); a leftover DATABASE_URL must not
	// look like it still selects a backend
	if os.Getenv("DATABASE_URL") != "" {
		log.Warn().Msg("DATABASE_URL is ignored: the delegator runs on SQLite only (" + store.EnvDir + ")")
	}
	dir := store.DirFromEnv()
	if dir == "" {
		return appConfig, errors.New(store.EnvDir + " is required")
	}
	retention, err := store.RetentionFromEnv()
	if err != nil {
		return appConfig, err
	}
	// must exist: a wrong path or unmounted volume must not start with an
	// empty allowlist
	sqlite, err := store.Open(context.Background(), dir, retention, false)
	if err != nil {
		return appConfig, err
	}
	log.Info().Str("dir", dir).Int("retentionDays", retention).Msg("delegator running on SQLite")

	feePayerErr := InitFeePayerPK(context.Background())

	app := fiber.New(fiber.Config{
		AppName:           "delegator " + version,
		EnablePrintRoutes: true,
		ErrorHandler:      CustomErrorHandler,
	})

	app.Use(fiberrecover.New(
		fiberrecover.Config{
			EnableStackTrace:  true,
			StackTraceHandler: CustomStackTraceHandler,
		},
	))
	// No CORS: no browser consumer; refuse browser writes, incl. no-cors simple POSTs (#2732).
	app.Use(crossorigin.Reject())
	// shared across requests, otherwise the cache is rebuilt empty on every
	// request and every sign hits the db for contract validation
	validContracts := new(sync.Map)
	validFunctions := new(sync.Map)
	app.Use(func(c *fiber.Ctx) error {
		c.Locals("feePayer", CurrentFeePayer())
		// wrapped: fasthttp closes io.Closer locals at the end of each request
		c.Locals("store", storeRef{sqlite})
		c.Locals("validContracts", validContracts)
		c.Locals("validFunctions", validFunctions)
		return c.Next()
	})

	if feePayerErr != nil {
		// serving continues so the non-signing routes stay up, but every signing
		// request will fail until the retry loop lands a usable key
		log.Error().Err(feePayerErr).Dur("retry_in", FeePayerRetryInterval).
			Msg("fee payer not initialized, signing is broken; retrying in background. To load one immediately: /api/v1/sign/initialize")
		startFeePayerRetry(app, FeePayerRetryInterval)
	}

	appConfig = AppConfig{
		Store: sqlite,
		App:   app,
	}
	return appConfig, nil
}

func InitFeePayerPK(ctx context.Context) error {
	// resolved into a local first: assigning the package var up front wiped a
	// usable key whenever a later reload failed
	if pk := os.Getenv("DELEGATOR_FEEPAYER_PK"); pk != "" {
		return setFeePayer(pk)
	}

	useOnePassword, _ := strconv.ParseBool(os.Getenv(EnvUseOnePassword))
	if !useOnePassword {
		// say why a pre-migration env no longer works instead of failing silently
		if os.Getenv("USE_VAULT") != "" || os.Getenv("USE_GOOGLE_SECRET_MANAGER") != "" {
			return errors.New("no fee payer source configured (USE_VAULT and USE_GOOGLE_SECRET_MANAGER are no longer supported: set DELEGATOR_FEEPAYER_PK or USE_1PASSWORD)")
		}
		return errors.New("no fee payer source configured")
	}

	pk, err := loadFeePayerFromOnePassword(ctx)
	if err != nil {
		return err
	}

	return setFeePayer(pk)
}

// ValidateFeePayerPK reports whether pk is a usable secp256k1 private key.
// Without this the delegator accepts an empty or truncated key and fails every
// signing request until it is restarted.
func ValidateFeePayerPK(pk string) error {
	if pk == "" {
		return errors.New("fee payer private key is empty")
	}
	if _, err := crypto.HexToECDSA(strings.TrimPrefix(pk, "0x")); err != nil {
		return fmt.Errorf("unusable fee payer private key: %w", err)
	}
	return nil
}

func setFeePayer(pk string) error {
	if err := ValidateFeePayerPK(pk); err != nil {
		return err
	}
	UpdateFeePayer(strings.TrimPrefix(pk, "0x"))
	return nil
}

// startFeePayerRetry launches the retry loop and ties its lifetime to the app.
// Setup runs once per test, so an uncancellable goroutine here
// would leak one retry loop per invocation, all racing to write feePayer.
// Returns the context so callers can observe cancellation.
func startFeePayerRetry(app *fiber.App, interval time.Duration) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	app.Hooks().OnShutdown(func() error {
		cancel()
		return nil
	})

	go retryFeePayerInit(ctx, interval)
	return ctx
}

// reloadFeePayer wraps InitFeePayerPK so a panic in a secret-store client ends
// only this attempt. On the retry goroutine there is no fiber recover
// middleware, so an unhandled panic would take the whole process down.
func reloadFeePayer(ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic while loading fee payer: %v", r)
		}
	}()
	return InitFeePayerPK(ctx)
}

// retryFeePayerInit reloads the key until one validates. Started only when the
// initial load failed, so the process recovers from a transient secret-store
// outage on its own instead of serving 500s until someone notices.
func retryFeePayerInit(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Error().Err(ctx.Err()).Msg("fee payer retry stopped before a usable key was loaded")
			return
		case <-ticker.C:
			if err := reloadFeePayer(ctx); err != nil {
				log.Error().Err(err).Dur("retry_in", interval).Msg("fee payer reload failed, retrying")
				continue
			}
			log.Info().Msg("fee payer key reloaded successfully, signing restored")
			return
		}
	}
}

func CustomErrorHandler(c *fiber.Ctx, err error) error {
	// Status code defaults to 500
	code := fiber.StatusInternalServerError

	// Retrieve the custom status code if it's a *fiber.Error
	var e *fiber.Error
	if errors.As(err, &e) {
		code = e.Code
	}

	// Set Content-Type: text/plain; charset=utf-8
	c.Set(fiber.HeaderContentType, fiber.MIMETextPlainCharsetUTF8)

	// Return status code with error message
	// | ${status} | ${ip} | ${method} | ${path} | ${error}",
	log.Error().Err(err).Str("call info", fmt.Sprintf("| %d | %s | %s | %s | %s\n", code, c.IP(), c.Method(), c.Path(), err.Error())).Msg("request failed")
	return c.Status(code).SendString(err.Error())
}

func CustomStackTraceHandler(_ *fiber.Ctx, e interface{}) {
	stackTrace := strings.Split(string(debug.Stack()), "\n")
	var failPoint string

	for _, line := range stackTrace {
		if strings.Contains(line, "controller.go") {
			path := strings.Split(strings.TrimSpace(line), " ")[0]
			splitted := strings.Split(path, "/")
			failPoint = splitted[len(splitted)-2] + "/" + splitted[len(splitted)-1]

			break
		}
	}
	log.Debug().Any("stacktrace", stackTrace).Str("failPoint", failPoint).Msgf("panic: %v", e)
	_, _ = os.Stderr.WriteString(fmt.Sprintf("%s\n", debug.Stack())) //nolint:errcheck // This will never fail
}

func GetFeePayer(c *fiber.Ctx) (string, error) {
	payer, ok := c.Locals("feePayer").(string)
	if !ok {
		return payer, errors.New("failed to get feePayer")
	} else {
		return payer, nil
	}
}

func UpdateFeePayer(newFeePayer string) {
	feePayerMu.Lock()
	defer feePayerMu.Unlock()
	feePayer = newFeePayer
}

// CurrentFeePayer returns the key the process is signing with.
func CurrentFeePayer() string {
	feePayerMu.RLock()
	defer feePayerMu.RUnlock()
	return feePayer
}

// storeRef holds the store in request locals without exposing Close, which
// fasthttp would call after every request.
type storeRef struct{ s *store.Store }

// GetStore returns the SQLite store, or nil when none is set in locals.
func GetStore(c *fiber.Ctx) *store.Store {
	ref, _ := c.Locals("store").(storeRef)
	return ref.s
}

func GetPublicKey(pk string) (string, error) {
	pk = strings.TrimPrefix(pk, "0x")

	if len(pk) == 110 {
		return "", fmt.Errorf("kaia wallet key is given instead of private key")
	}

	privateKeyECDSA, err := crypto.HexToECDSA(pk)
	if err != nil {
		return "", fmt.Errorf("failed to convert private key to ECDSA: %w", err)
	}

	publicKey := privateKeyECDSA.Public()

	publicKeyECDSA, ok := publicKey.(*ecdsa.PublicKey)
	if !ok {
		// err is nil on this branch; calling err.Error() here panicked
		return "", errors.New("failed to convert public key to ECDSA format")
	}

	address := crypto.PubkeyToAddress(*publicKeyECDSA)
	return address.String(), nil
}
