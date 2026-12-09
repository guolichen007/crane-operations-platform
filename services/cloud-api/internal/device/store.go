package device

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	contract "github.com/guolichen007/crane-operations-platform/contracts/go"
	shadoworder "github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/shadow"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/telemetry"
	"sync"
	"time"
)

type Store struct {
	DB       *sql.DB
	mu       sync.RWMutex
	cache    map[string]contract.Shadow
	sample   map[string]time.Time
	devLocks map[string]*sync.Mutex
}

func New(ctx context.Context, db *sql.DB) (*Store, error) {
	s := &Store{
		DB:       db,
		cache:    map[string]contract.Shadow{},
		sample:   map[string]time.Time{},
		devLocks: map[string]*sync.Mutex{},
	}
	rows, e := db.QueryContext(ctx, "SELECT payload_json FROM device_shadow")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		var v contract.Shadow
		if e = json.Unmarshal(b, &v); e != nil {
			return nil, e
		}
		s.cache[v.DeviceId] = v
	}
	return s, rows.Err()
}

func (s *Store) deviceMutex(id string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.devLocks[id]
	if !ok {
		m = &sync.Mutex{}
		s.devLocks[id] = m
	}
	return m
}

func (s *Store) Get(id string) (contract.Shadow, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.cache[id]
	return v, ok
}

func (s *Store) List() []contract.Shadow {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v := make([]contract.Shadow, 0, len(s.cache))
	for _, m := range s.cache {
		v = append(v, m)
	}
	return v
}

// Apply serializes updates per device instead of holding a global store lock across DB I/O.
func (s *Store) Apply(ctx context.Context, m contract.Envelope) (bool, error) {
	dmu := s.deviceMutex(m.DeviceId)
	dmu.Lock()
	defer dmu.Unlock()

	s.mu.RLock()
	old := s.cache[m.DeviceId]
	lastSample := s.sample[m.DeviceId]
	s.mu.RUnlock()

	next, accepted := shadoworder.Merge(old, m, time.Now().UTC())
	if !accepted {
		return false, nil
	}
	b, e := json.Marshal(next)
	if e != nil {
		return false, e
	}
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return false, e
	}
	defer tx.Rollback()
	if source, legacy := legacySource(m.DeviceId); legacy {
		if _, e = tx.ExecContext(ctx, "INSERT INTO devices(id,project_id,source_mode) VALUES($1,$2,$3) ON CONFLICT DO NOTHING", m.DeviceId, m.ProjectId, source); e != nil {
			return false, e
		}
	}
	// MQTT may update a registered runtime, but cannot provision a Fleet identity.
	var project string
	if e = tx.QueryRowContext(ctx, "SELECT project_id FROM devices WHERE id=$1 FOR SHARE", m.DeviceId).Scan(&project); e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			return false, ErrRuntimeNotRegistered
		}
		return false, e
	}
	if project != m.ProjectId {
		return false, ErrRuntimeProvenanceMismatch
	}
	if _, e = tx.ExecContext(ctx, "INSERT INTO device_shadow(device_id,payload_json,updated_at,version) VALUES($1,$2,$3,$4) ON CONFLICT(device_id) DO UPDATE SET payload_json=excluded.payload_json,updated_at=excluded.updated_at,version=excluded.version", m.DeviceId, b, next.UpdatedAt, next.Version); e != nil {
		return false, e
	}
	if m.Kind == "HEARTBEAT" {
		_, e = tx.ExecContext(ctx, "INSERT INTO device_heartbeats VALUES($1,$2) ON CONFLICT(device_id) DO UPDATE SET observed_at=excluded.observed_at", m.DeviceId, next.UpdatedAt)
		if e != nil {
			return false, e
		}
	}
	writeSample := m.Kind == "LIVE" && time.Since(lastSample) >= telemetry.SampleInterval
	if writeSample {
		payload, _ := json.Marshal(m)
		received := time.Now().UTC()
		if _, e = tx.ExecContext(ctx, "INSERT INTO telemetry_samples(device_id,sampled_at,payload_json,source_sent_at,cloud_received_at,boot_id,boot_seq,sequence,late_arrival) VALUES($1,$2,$3,$4,$5,$6,$7,$8,($5::timestamptz-$4::timestamptz))", m.DeviceId, next.UpdatedAt, payload, m.SentAt, received, m.BootId, m.BootSeq, m.Sequence); e != nil {
			return false, e
		}
	}
	if e = tx.Commit(); e != nil {
		return false, e
	}
	s.mu.Lock()
	if writeSample {
		s.sample[m.DeviceId] = time.Now()
	}
	s.cache[m.DeviceId] = next
	s.mu.Unlock()
	return true, nil
}

// Only the retained count-mode fixture can infer simulation provenance without inventory.
func legacySource(id string) (string, bool) {
	if id == "TEST-001" {
		return "TEST", true
	}
	if len(id) == 7 && id[:4] == "SIM-" && id[4] == '0' && id[5] >= '0' && id[5] <= '2' && id[6] >= '0' && id[6] <= '9' && id >= "SIM-001" && id <= "SIM-020" {
		return "SIMULATION", true
	}
	return "", false
}
