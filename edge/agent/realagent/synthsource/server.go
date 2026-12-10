// Package synthsource provides an anonymous, isolated synthetic HTTP V1.2 test fixture server
// for R-F01 testing (T04, T05, T06, T07, T09, T10, T12).
//
// Contains ZERO real customer IDs, ZERO private site addresses, and ZERO real credentials.
// Strictly enforces GET-only access (non-GET requests increment WriteAttemptCount and return 405).
package synthsource

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type SignalState struct {
	Value      any     `json:"value"`
	Unit       *string `json:"unit"`
	Quality    string  `json:"quality"`
	ObservedAt *string `json:"observedAt"`
	SourceTime *string `json:"sourceTime"`
	TimeBasis  string  `json:"timeBasis"`
}

type MeterState struct {
	MeterCode    string  `json:"meterCode"`
	PointCode    string  `json:"pointCode"`
	Metric       string  `json:"metric"`
	FactID       string  `json:"factId"`
	SourceSeq    *string `json:"sourceSeq"`
	CounterEpoch *string `json:"counterEpoch"`
	ObservedAt   *string `json:"observedAt"`
	TimeBasis    string  `json:"timeBasis"`
	Unit         string  `json:"unit"`
	Quality      string  `json:"quality"`
	Value        *string `json:"value"`
	BusinessDate *string `json:"businessDate"`
	Revision     *int64  `json:"revision"`
	Finality     *string `json:"finality"`
}

type EventItem struct {
	Cursor       string  `json:"-"`
	FactID       string  `json:"factId"`
	SourceSeq    *string `json:"sourceSeq"`
	OccurredAt   *string `json:"occurredAt"`
	TimeBasis    string  `json:"timeBasis"`
	ConditionKey string  `json:"conditionKey"`
	InstanceID   string  `json:"instanceId"`
	EventType    string  `json:"eventType"`
	Severity     string  `json:"severity"`
	Code         string  `json:"code"`
	Text         string  `json:"text"`
}

type ActiveAlarmItem struct {
	ConditionKey string  `json:"conditionKey"`
	InstanceID   string  `json:"instanceId"`
	Severity     string  `json:"severity"`
	Code         string  `json:"code"`
	Text         string  `json:"text"`
	OccurredAt   *string `json:"occurredAt,omitempty"`
	TimeBasis    string  `json:"timeBasis"`
}

type DeviceFixture struct {
	AssetDeviceID         string
	SourceEpoch           string
	ControllerHealth      string
	SensorHealth          string
	Signals               map[string]SignalState
	Meters                []MeterState
	Events                []EventItem
	ActiveAlarms          []ActiveAlarmItem
	AlarmStateComplete    *bool // nil defaults to true
	AlarmStateUnsupported bool
	MinValidCursor        int // cursors below this return HTTP 410 Gone
	Delay                 time.Duration
	FailStatus            int // if non-zero, returns this HTTP error status
}

type Server struct {
	mu               sync.RWMutex
	devices          map[string]*DeviceFixture
	ReadCount        atomic.Int64
	InFlight         atomic.Int64
	MaxInFlight      atomic.Int64
	WriteAttempts    atomic.Int64
	RedirectMode     atomic.Bool
	SyntheticFixture bool
}

func NewServer() *Server {
	return &Server{
		devices:          map[string]*DeviceFixture{},
		SyntheticFixture: true,
	}
}

func (s *Server) SetDevice(d *DeviceFixture) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.devices[d.AssetDeviceID] = d
}

func (s *Server) UpdateDevice(assetID string, fn func(*DeviceFixture)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.devices[assetID]; ok {
		fn(d)
	}
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			s.WriteAttempts.Add(1)
			http.Error(w, "method not allowed: read-only fixture", http.StatusMethodNotAllowed)
			return
		}
		if s.RedirectMode.Load() {
			http.Redirect(w, r, "http://127.0.0.1:1/forbidden", http.StatusFound)
			return
		}
		cur := s.InFlight.Add(1)
		defer s.InFlight.Add(-1)
		for {
			prev := s.MaxInFlight.Load()
			if cur <= prev || s.MaxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		s.ReadCount.Add(1)

		// Expected paths: /api/crane/v1/devices/{assetId}/{snapshot|meters|events|alarms/active}
		trimmed := strings.TrimPrefix(r.URL.Path, "/api/crane/v1/devices/")
		parts := strings.Split(trimmed, "/")
		if len(parts) < 2 || len(parts) > 3 {
			http.NotFound(w, r)
			return
		}
		assetID := parts[0]
		kind := strings.Join(parts[1:], "/")

		s.mu.RLock()
		dev, ok := s.devices[assetID]
		if !ok {
			s.mu.RUnlock()
			http.NotFound(w, r)
			return
		}
		delay := dev.Delay
		failStatus := dev.FailStatus
		epoch := dev.SourceEpoch
		ctrlH := dev.ControllerHealth
		sensH := dev.SensorHealth
		// Snapshot copies under read lock
		sigs := make(map[string]SignalState, len(dev.Signals))
		for k, v := range dev.Signals {
			sigs[k] = v
		}
		meters := append([]MeterState(nil), dev.Meters...)
		events := append([]EventItem(nil), dev.Events...)
		activeAlarms := append([]ActiveAlarmItem(nil), dev.ActiveAlarms...)
		alarmStateComplete := true
		if dev.AlarmStateComplete != nil {
			alarmStateComplete = *dev.AlarmStateComplete
		}
		alarmStateUnsupported := dev.AlarmStateUnsupported
		minCur := dev.MinValidCursor
		s.mu.RUnlock()

		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if failStatus != 0 {
			http.Error(w, fmt.Sprintf("injected status %d", failStatus), failStatus)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch kind {
		case "snapshot":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schemaVersion":     "1.2-ext",
				"assetDeviceId":     assetID,
				"deviceId":          assetID,
				"sourceEpoch":       epoch,
				"sampledAt":         nil,
				"sampledAtVerified": false,
				"controllerHealth":  ctrlH,
				"sensorHealth":      sensH,
				"signals":           sigs,
			})
		case "meters":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schemaVersion": "1.2-ext",
				"assetDeviceId": assetID,
				"deviceId":      assetID,
				"sourceEpoch":   epoch,
				"meters":        meters,
			})
		case "events":
			after := r.URL.Query().Get("after")
			limit := 100
			if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 && l <= 100 {
				limit = l
			}
			afterIdx := 0
			if after != "" {
				n, err := strconv.Atoi(after)
				if err != nil {
					http.Error(w, "invalid cursor", http.StatusBadRequest)
					return
				}
				if n < minCur {
					http.Error(w, "cursor expired", http.StatusGone)
					return
				}
				afterIdx = n
			}
			filtered := make([]EventItem, 0)
			nextCursor := after
			for i, ev := range events {
				seqNum := i + 1
				if seqNum <= afterIdx {
					continue
				}
				if len(filtered) >= limit {
					break
				}
				filtered = append(filtered, ev)
				nextCursor = strconv.Itoa(seqNum)
			}
			hasMore := afterIdx+len(filtered) < len(events)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schemaVersion": "1.2-ext",
				"assetDeviceId": assetID,
				"deviceId":      assetID,
				"sourceEpoch":   epoch,
				"nextCursor":    nextCursor,
				"hasMore":       hasMore,
				"events":        filtered,
			})
		case "alarms/active":
			if alarmStateUnsupported {
				http.NotFound(w, r)
				return
			}
			through := strconv.Itoa(len(events))
			if through == "0" && minCur > 0 {
				through = strconv.Itoa(minCur)
			}
			for i := range activeAlarms {
				if activeAlarms[i].TimeBasis == "" {
					activeAlarms[i].TimeBasis = "SOURCE_TIME"
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schemaVersion":    "1.2-ext",
				"assetDeviceId":    assetID,
				"deviceId":         assetID,
				"sourceEpoch":      epoch,
				"scope":            "default",
				"snapshotId":       fmt.Sprintf("syn-snap-%s-%s", epoch, through),
				"complete":         alarmStateComplete,
				"asOf":             time.Now().UTC().Format(time.RFC3339Nano),
				"throughCursor":    through,
				"activeConditions": activeAlarms,
			})
		default:
			http.NotFound(w, r)
		}
	})
}

func StrPtr(s string) *string { return &s }
func Int64Ptr(v int64) *int64 { return &v }
