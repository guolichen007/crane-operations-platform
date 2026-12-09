package realagent

import (
	"sync"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
)

// LatestStore holds the latest immutable ObservationBatch from local acquisition.
// Network slowness or outbox backlogs never block Store or Load.
type LatestStore struct {
	mu           sync.RWMutex
	hasValue     bool
	batch        ObservationBatch
	lastReadAt   time.Time
	readErrors   int64
	lastErrorMsg string
}

func (s *LatestStore) Store(batch ObservationBatch) {
	cp := cloneBatch(batch)
	s.mu.Lock()
	s.hasValue = true
	s.batch = cp
	s.lastReadAt = cp.ReadAt
	s.lastErrorMsg = ""
	s.mu.Unlock()
}

func (s *LatestStore) RecordError(err error) {
	s.mu.Lock()
	s.readErrors++
	if err != nil {
		s.lastErrorMsg = err.Error()
	}
	s.mu.Unlock()
}

func (s *LatestStore) Load() (ObservationBatch, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.hasValue {
		return ObservationBatch{}, false
	}
	return cloneBatch(s.batch), true
}

func (s *LatestStore) Health() (lastRead *time.Time, readErrors int64, ctrlHealth, sensorHealth string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.lastReadAt.IsZero() {
		t := s.lastReadAt
		lastRead = &t
	}
	ctrlHealth, sensorHealth = "UNKNOWN", "UNKNOWN"
	if s.hasValue {
		ctrlHealth = s.batch.ControllerHealth
		sensorHealth = s.batch.SensorHealth
	}
	return lastRead, s.readErrors, ctrlHealth, sensorHealth
}

func cloneBatch(b ObservationBatch) ObservationBatch {
	out := b
	out.Observations = make([]contractv2.Observation, len(b.Observations))
	for i, o := range b.Observations {
		cp := o
		if o.NumberValue != nil {
			v := *o.NumberValue
			cp.NumberValue = &v
		}
		if o.EnumValue != nil {
			v := *o.EnumValue
			cp.EnumValue = &v
		}
		if o.BoolValue != nil {
			v := *o.BoolValue
			cp.BoolValue = &v
		}
		if o.Unit != nil {
			v := *o.Unit
			cp.Unit = &v
		}
		if o.ObservedAt != nil {
			v := *o.ObservedAt
			cp.ObservedAt = &v
		}
		if o.SourceTime != nil {
			v := *o.SourceTime
			cp.SourceTime = &v
		}
		out.Observations[i] = cp
	}
	return out
}
