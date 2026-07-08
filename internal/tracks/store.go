// Package tracks is squawkd's persistence layer for session + path history.
// One SQLite database (modernc.org/sqlite, pure Go — keeps the cross-compile
// story CGO-free) under the cache dir holds:
//
//   - `sessions`: one row per contiguous-visibility window for a noteworthy
//     airframe. Live sessions have end_ts IS NULL.
//   - `path_points`: the lat/lon breadcrumbs sampled during each session at
//     the configured `tracking.sample_interval`.
//
// A prune job (called at startup and every 24 h by the main loop) removes
// sessions older than `tracking.retention` and their cascaded path points.
package tracks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// Session matches one row in the sessions table; path points are stored
// separately and fetched via GetPath.
type Session struct {
	ID       int64      `json:"id"`
	Hex      string     `json:"hex"`
	Callsign string     `json:"callsign,omitempty"`
	Tail     string     `json:"tail,omitempty"`
	Category string     `json:"category"`
	Operator string     `json:"operator,omitempty"`
	Source   string     `json:"source,omitempty"`
	StartTS  time.Time  `json:"start_ts"`
	EndTS    *time.Time `json:"end_ts,omitempty"`
	Regions  []string   `json:"regions,omitempty"`
	Lat      *float64   `json:"lat,omitempty"`
	Lon      *float64   `json:"lon,omitempty"`
	Altitude *int       `json:"altitude,omitempty"`
	Speed    *int       `json:"speed,omitempty"`
	Track    *int       `json:"track,omitempty"`
}

// PathPoint is one sample inside a session's flight path.
type PathPoint struct {
	TS       time.Time `json:"ts"`
	Lat      float64   `json:"lat"`
	Lon      float64   `json:"lon"`
	Altitude *int      `json:"altitude,omitempty"`
	Speed    *int      `json:"speed,omitempty"`
	Track    *int      `json:"track,omitempty"`
}

// Store is the thread-safe handle. All methods serialize through the
// underlying *sql.DB, which modernc's driver guards with its own locking.
type Store struct {
	db *sql.DB
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS sessions (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    hex        TEXT NOT NULL,
    callsign   TEXT,
    tail       TEXT,
    category   TEXT NOT NULL,
    operator   TEXT,
    source     TEXT,
    start_ts   INTEGER NOT NULL,   -- unix seconds (UTC)
    end_ts     INTEGER,            -- NULL while the session is open
    regions    TEXT,               -- JSON array of region names
    last_lat   REAL,
    last_lon   REAL,
    last_alt   INTEGER,
    last_spd   INTEGER,
    last_trk   INTEGER
);
CREATE INDEX IF NOT EXISTS idx_sessions_start    ON sessions(start_ts);
CREATE INDEX IF NOT EXISTS idx_sessions_end      ON sessions(end_ts);
CREATE INDEX IF NOT EXISTS idx_sessions_hex      ON sessions(hex);

CREATE TABLE IF NOT EXISTS path_points (
    session_id INTEGER NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    ts         INTEGER NOT NULL,   -- unix seconds (UTC)
    lat        REAL NOT NULL,
    lon        REAL NOT NULL,
    altitude   INTEGER,
    speed      INTEGER,
    track      INTEGER
);
CREATE INDEX IF NOT EXISTS idx_path_session ON path_points(session_id);
CREATE INDEX IF NOT EXISTS idx_path_ts      ON path_points(ts);
`

// Open creates (or opens) the database at path. Foreign keys are enabled so
// deleting a session cascades its path_points.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	// SQLite writes serialize — a single connection is simpler than tuning
	// concurrent-connection semantics for what is a one-writer workload.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), schemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("tracks: schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// OpenSession inserts a new session row and returns its id. Callers hold
// the id in their in-memory activeSession so subsequent AppendPoint / Close
// calls target the right row.
func (s *Store) OpenSession(sess Session) (int64, error) {
	regionsJSON, _ := json.Marshal(sess.Regions)
	res, err := s.db.Exec(`
		INSERT INTO sessions (hex, callsign, tail, category, operator, source, start_ts, regions)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, sess.Hex, nullStr(sess.Callsign), nullStr(sess.Tail), sess.Category,
		nullStr(sess.Operator), nullStr(sess.Source),
		sess.StartTS.UTC().Unix(), string(regionsJSON))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// AppendPoint records one sample inside an open session.
func (s *Store) AppendPoint(sessionID int64, p PathPoint) error {
	_, err := s.db.Exec(`
		INSERT INTO path_points (session_id, ts, lat, lon, altitude, speed, track)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, sessionID, p.TS.UTC().Unix(), p.Lat, p.Lon,
		nullInt(p.Altitude), nullInt(p.Speed), nullInt(p.Track))
	return err
}

// CloseSession stamps end_ts, refreshes the unioned regions list, and
// records the last known position / speed / track. Called by the auto-
// classifier when a session times out.
func (s *Store) CloseSession(sessionID int64, sess Session) error {
	regionsJSON, _ := json.Marshal(sess.Regions)
	end := sess.StartTS.Unix()
	if sess.EndTS != nil {
		end = sess.EndTS.UTC().Unix()
	}
	_, err := s.db.Exec(`
		UPDATE sessions
		   SET end_ts = ?, regions = ?, callsign = ?, tail = ?, operator = ?, source = ?,
		       category = ?, last_lat = ?, last_lon = ?, last_alt = ?, last_spd = ?, last_trk = ?
		 WHERE id = ?
	`, end, string(regionsJSON), nullStr(sess.Callsign), nullStr(sess.Tail),
		nullStr(sess.Operator), nullStr(sess.Source), sess.Category,
		nullFloat(sess.Lat), nullFloat(sess.Lon),
		nullInt(sess.Altitude), nullInt(sess.Speed), nullInt(sess.Track),
		sessionID)
	return err
}

// Prune deletes sessions that started before `cutoff`. Path points cascade
// via the FK. Returns the number of sessions removed.
func (s *Store) Prune(cutoff time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM sessions WHERE start_ts < ?`, cutoff.UTC().Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListFinalized returns the most recent N closed sessions (end_ts NOT
// NULL), newest first. Used by /api/sightings to render the log.
func (s *Store) ListFinalized(limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.Query(`
		SELECT id, hex, callsign, tail, category, operator, source,
		       start_ts, end_ts, regions, last_lat, last_lon, last_alt, last_spd, last_trk
		  FROM sessions
		 WHERE end_ts IS NOT NULL
		 ORDER BY end_ts DESC
		 LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSessions(rows)
}

// GetSession fetches one session by id, regardless of open/closed state.
func (s *Store) GetSession(id int64) (*Session, error) {
	rows, err := s.db.Query(`
		SELECT id, hex, callsign, tail, category, operator, source,
		       start_ts, end_ts, regions, last_lat, last_lon, last_alt, last_spd, last_trk
		  FROM sessions
		 WHERE id = ?
	`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list, err := scanSessions(rows)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errors.New("not found")
	}
	return &list[0], nil
}

// OrphanSession marks a session as shutdown-orphaned: it updates the
// "last-known" position fields and unioned regions, but leaves end_ts
// NULL so a subsequent startup knows this session may be resumable.
// Called by AutoClassifier.FlushAll on clean shutdown.
func (s *Store) OrphanSession(sessionID int64, sess Session) error {
	regionsJSON, _ := json.Marshal(sess.Regions)
	_, err := s.db.Exec(`
		UPDATE sessions
		   SET end_ts = NULL, regions = ?, callsign = ?, tail = ?, operator = ?, source = ?,
		       category = ?, last_lat = ?, last_lon = ?, last_alt = ?, last_spd = ?, last_trk = ?
		 WHERE id = ?
	`, string(regionsJSON), nullStr(sess.Callsign), nullStr(sess.Tail),
		nullStr(sess.Operator), nullStr(sess.Source), sess.Category,
		nullFloat(sess.Lat), nullFloat(sess.Lon),
		nullInt(sess.Altitude), nullInt(sess.Speed), nullInt(sess.Track),
		sessionID)
	return err
}

// ListOrphanedSessions returns every session with end_ts IS NULL —
// i.e. sessions that were open at shutdown (or during a crash) and can
// potentially be resumed if the airframe is still broadcasting.
func (s *Store) ListOrphanedSessions() ([]Session, error) {
	rows, err := s.db.Query(`
		SELECT id, hex, callsign, tail, category, operator, source,
		       start_ts, end_ts, regions, last_lat, last_lon, last_alt, last_spd, last_trk
		  FROM sessions
		 WHERE end_ts IS NULL
		 ORDER BY start_ts ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSessions(rows)
}

// LastPointTS returns the timestamp of the most recent path_point for the
// given session, or zero if the session has no samples yet. Used during
// rehydration to recover the pre-shutdown lastSeen time.
func (s *Store) LastPointTS(sessionID int64) (time.Time, error) {
	var ts sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(ts) FROM path_points WHERE session_id = ?`, sessionID).Scan(&ts)
	if err != nil {
		return time.Time{}, err
	}
	if !ts.Valid {
		return time.Time{}, nil
	}
	return time.Unix(ts.Int64, 0).UTC(), nil
}

// GetPath returns the ordered path samples for a session.
func (s *Store) GetPath(sessionID int64) ([]PathPoint, error) {
	rows, err := s.db.Query(`
		SELECT ts, lat, lon, altitude, speed, track
		  FROM path_points
		 WHERE session_id = ?
		 ORDER BY ts ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PathPoint
	for rows.Next() {
		var (
			ts       int64
			lat, lon float64
			alt, spd, trk sql.NullInt64
		)
		if err := rows.Scan(&ts, &lat, &lon, &alt, &spd, &trk); err != nil {
			return nil, err
		}
		p := PathPoint{TS: time.Unix(ts, 0).UTC(), Lat: lat, Lon: lon}
		if alt.Valid {
			v := int(alt.Int64)
			p.Altitude = &v
		}
		if spd.Valid {
			v := int(spd.Int64)
			p.Speed = &v
		}
		if trk.Valid {
			v := int(trk.Int64)
			p.Track = &v
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func scanSessions(rows *sql.Rows) ([]Session, error) {
	var out []Session
	for rows.Next() {
		var (
			s          Session
			callsign, tail, operator, source, regionsJSON sql.NullString
			endTS                                         sql.NullInt64
			startTS                                       int64
			lat, lon                                      sql.NullFloat64
			alt, spd, trk                                 sql.NullInt64
		)
		if err := rows.Scan(&s.ID, &s.Hex, &callsign, &tail, &s.Category,
			&operator, &source, &startTS, &endTS, &regionsJSON,
			&lat, &lon, &alt, &spd, &trk); err != nil {
			return nil, err
		}
		s.StartTS = time.Unix(startTS, 0).UTC()
		if endTS.Valid {
			t := time.Unix(endTS.Int64, 0).UTC()
			s.EndTS = &t
		}
		if callsign.Valid {
			s.Callsign = callsign.String
		}
		if tail.Valid {
			s.Tail = tail.String
		}
		if operator.Valid {
			s.Operator = operator.String
		}
		if source.Valid {
			s.Source = source.String
		}
		if regionsJSON.Valid && regionsJSON.String != "" {
			_ = json.Unmarshal([]byte(regionsJSON.String), &s.Regions)
		}
		if lat.Valid {
			v := lat.Float64
			s.Lat = &v
		}
		if lon.Valid {
			v := lon.Float64
			s.Lon = &v
		}
		if alt.Valid {
			v := int(alt.Int64)
			s.Altitude = &v
		}
		if spd.Valid {
			v := int(spd.Int64)
			s.Speed = &v
		}
		if trk.Valid {
			v := int(trk.Int64)
			s.Track = &v
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullFloat(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}
