package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"bisonai.com/orakl/node/pkg/nodestate"
	"bisonai.com/orakl/node/pkg/utils/sqlitedb"
)

const stateUsage = `usage: nodebin state <command>

Node state (signer keyring + latest round per config) is stored in the SQLite
file at $NODE_SQLITE_PATH. nodebin refuses to start if the file is missing.

commands:
  init              create an empty store for a fresh node (refused if the
                    file exists); the signer keyring is then seeded from
                    SIGNER_PK on first start
  import            deprecated: refused (PostgreSQL is retired, the SQLite
                    store is the source of truth; fresh nodes use init)
  list              print signer key addresses + states and latest rounds
                    (never prints private keys)
`

func runState(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("%s", stateUsage)
	}

	switch args[0] {
	case "import":
		// refused with any flags, before reading env or the SQLite file:
		// -force would replace the store and delete the signer keyring (#2953)
		return errStateImportDeprecated
	case "init":
		if len(args) != 1 {
			return fmt.Errorf("%s", stateUsage)
		}
		return runStateInit(ctx, stdout)
	case "list":
		if len(args) != 1 {
			return fmt.Errorf("%s", stateUsage)
		}
		return runStateList(ctx, stdout)
	default:
		return fmt.Errorf("%s", stateUsage)
	}
}

var errStateImportDeprecated = errors.New("nodebin state import is deprecated and disabled: PostgreSQL is retired and the SQLite store ($NODE_SQLITE_PATH) is the source of truth; use `nodebin state init` for a fresh node")

func runStateInit(ctx context.Context, stdout io.Writer) error {
	path, err := sqlitedb.PathFromEnv(nodestate.EnvPath, false)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	store, err := nodestate.Open(ctx, path)
	if err != nil {
		return err
	}
	if err := store.Close(); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "created empty store %s\n", path)
	return nil
}

// runStateList prints key metadata and rounds; pk is never printed.
func runStateList(ctx context.Context, stdout io.Writer) error {
	// a missing file is a mistake (wrong path, unmounted volume)
	store, err := nodestate.OpenFromEnv(ctx, true)
	if err != nil {
		return err
	}
	defer store.Close()

	snap, err := store.Snapshot(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintln(stdout, "signer keys (address, state, tx_hash, updated_at):")
	for _, k := range snap.Keys {
		fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", deref(k.Address), k.State, deref(k.TxHash), k.UpdatedAt.Format(time.RFC3339))
	}
	fmt.Fprintln(stdout, "latest rounds (config, round):")
	for _, r := range snap.Rounds {
		fmt.Fprintf(stdout, "%s\t%d\n", r.ConfigName, r.Round)
	}
	return nil
}

func deref(s *string) string {
	if s == nil || *s == "" {
		return "-"
	}
	return *s
}
