// Package peerstore persists boot API peers in a local SQLite file.
package peerstore

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"bisonai.com/orakl/node/pkg/utils/sqlitedb"
)

// EnvPath is the env var holding the SQLite file path.
const EnvPath = "BOOT_SQLITE_PATH"

const schema = `
CREATE TABLE IF NOT EXISTS peers (
	id  INTEGER PRIMARY KEY AUTOINCREMENT,
	url TEXT NOT NULL UNIQUE
);`

const insertQuery = "INSERT INTO peers (url) VALUES (?) ON CONFLICT(url) DO NOTHING RETURNING id, url"

var ErrPathNotSet = errors.New(EnvPath + " environment variable not set")

type Peer struct {
	ID  int64  `db:"id" json:"id"`
	Url string `db:"url" json:"url"`
}

type Store struct {
	db *sql.DB

	// orders Register against DeleteStale; in memory only, as both run in the
	// boot API process
	mu         sync.Mutex
	registers  uint64            // count of Register calls
	lastByPeer map[string]uint64 // url -> registers at its last Register
}

// OpenFromEnv opens the store at the path in BOOT_SQLITE_PATH. With
// mustExist, a missing file is an error instead of a new empty store, so a
// wrong path or unmounted volume fails loudly.
func OpenFromEnv(ctx context.Context, mustExist bool) (*Store, error) {
	path := os.Getenv(EnvPath)
	if path == "" {
		return nil, ErrPathNotSet
	}
	if mustExist {
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("peer store %s: %w", path, err)
		}
	}
	return Open(ctx, path)
}

// Open opens (creating if missing) the SQLite file at path and ensures the schema.
func Open(ctx context.Context, path string) (*Store, error) {
	db, err := sqlitedb.Open(ctx, path, schema)
	if err != nil {
		return nil, fmt.Errorf("peer store: %w", err)
	}
	return &Store{db: db, lastByPeer: map[string]uint64{}}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// Ping checks the store is reachable.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// Insert adds peerURL. If it already exists nothing changes and it returns a
// zero Peer with inserted=false (same as Postgres ON CONFLICT DO NOTHING).
func (s *Store) Insert(ctx context.Context, peerURL string) (Peer, bool, error) {
	if peerURL == "" {
		return Peer{}, false, errors.New("empty url")
	}
	var p Peer
	err := s.db.QueryRowContext(ctx, insertQuery, peerURL).Scan(&p.ID, &p.Url)
	if errors.Is(err, sql.ErrNoRows) {
		return Peer{}, false, nil
	}
	if err != nil {
		return Peer{}, false, err
	}
	return p, true, nil
}

// List returns all peers ordered by id; never nil, so it encodes as [] in JSON.
func (s *Store) List(ctx context.Context) ([]Peer, error) {
	return scanPeers(s.db.QueryContext(ctx, "SELECT id, url FROM peers ORDER BY id"))
}

// Register adds peerURL and returns the peers known before it, so without
// itself unless already stored, ordered by id and never nil. Of two peers
// registering at the same time, one always gets the other: both steps are one
// transaction, whose first statement is the write, so it holds the SQLite
// write lock (also against other processes) before it reads.
func (s *Store) Register(ctx context.Context, peerURL string) ([]Peer, error) {
	if peerURL == "" {
		return nil, errors.New("empty url")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var added Peer // stays zero, matching no row, if already stored
	err = tx.QueryRowContext(ctx, insertQuery, peerURL).Scan(&added.ID, &added.Url)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	peers, err := scanPeers(tx.QueryContext(ctx, "SELECT id, url FROM peers WHERE id <> ? ORDER BY id", added.ID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.registers++
	s.lastByPeer[peerURL] = s.registers
	return peers, nil
}

// Mark returns a point in time for DeleteStale.
func (s *Store) Mark() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.registers
}

// DeleteStale deletes p unless it registered again after mark, so a check that
// started before cannot remove a peer that came back meanwhile. Reports
// whether a row was removed.
func (s *Store) DeleteStale(ctx context.Context, p Peer, mark uint64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastByPeer[p.Url] > mark {
		return false, nil
	}
	removed, err := s.DeleteByID(ctx, p.ID)
	if err == nil {
		delete(s.lastByPeer, p.Url)
	}
	return removed, err
}

func scanPeers(rows *sql.Rows, err error) ([]Peer, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := []Peer{}
	for rows.Next() {
		var p Peer
		if err := rows.Scan(&p.ID, &p.Url); err != nil {
			return nil, err
		}
		result = append(result, p)
	}
	return result, rows.Err()
}

// DeleteByID deletes the peer with id; reports whether a row was removed.
func (s *Store) DeleteByID(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM peers WHERE id = ?", id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ImportURLs inserts one url per line from r in one transaction, skipping
// blank lines and urls already stored. If validate is set, an invalid line
// aborts the whole import. Input is read before the write transaction starts,
// so a slow reader does not hold the SQLite write lock. Returns the number of
// new peers.
func (s *Store) ImportURLs(ctx context.Context, r io.Reader, validate func(string) error) (int, error) {
	var urls []string
	scanner := bufio.NewScanner(r)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if validate != nil {
			if err := validate(line); err != nil {
				return 0, fmt.Errorf("line %d: %w", lineNo, err)
			}
		}
		urls = append(urls, line)
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	n := 0
	for _, u := range urls {
		res, err := tx.ExecContext(ctx, "INSERT INTO peers (url) VALUES (?) ON CONFLICT(url) DO NOTHING", u)
		if err != nil {
			return 0, err
		}
		added, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		n += int(added)
	}
	return n, tx.Commit()
}
