package app

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/identity"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/alarm"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/v2ingest"
)

// registerCommissioning adds R-F01 F3 read-only REAL commissioning and isolated diagnostics endpoints.
// Every route enforces project scope first via assetFor(..., CapRead): out-of-scope assets return 404.
func (h *apiHandler) registerCommissioning(api *http.ServeMux) {
	api.HandleFunc("GET /api/v1/assets/{id}/commissioning", func(w http.ResponseWriter, r *http.Request) {
		assetID, _, ok := h.assetFor(w, r, identity.CapRead)
		if !ok {
			return
		}
		list, err := commissioning.GetByAsset(r.Context(), h.db, assetID)
		if err != nil {
			respondAPI(w, 503, map[string]string{"error": "database unavailable"})
			return
		}
		respondAPI(w, 200, map[string]any{
			"assetId": assetID,
			"items":   list,
		})
	})

	api.HandleFunc("GET /api/v1/assets/{id}/diagnostics", func(w http.ResponseWriter, r *http.Request) {
		assetID, _, ok := h.assetFor(w, r, identity.CapRead)
		if !ok {
			return
		}
		view, err := v2ingest.GetAssetDiagnostics(r.Context(), h.db, assetID, v2ingest.Config{}, time.Now().UTC())
		if err != nil {
			respondAPI(w, 503, map[string]string{"error": "database unavailable"})
			return
		}
		respondAPI(w, 200, view)
	})

	api.HandleFunc("GET /api/v1/assets/{id}/diagnostics/history", func(w http.ResponseWriter, r *http.Request) {
		assetID, _, ok := h.assetFor(w, r, identity.CapRead)
		if !ok {
			return
		}
		q := r.URL.Query()
		filter := v2ingest.HistoryFilter{
			SignalCode: q.Get("signalCode"),
			Cursor:     q.Get("cursor"),
		}
		if lStr := q.Get("limit"); lStr != "" {
			n, err := strconv.Atoi(lStr)
			if err != nil || n < 1 || n > 200 {
				respondAPI(w, 400, map[string]string{"error": "invalid limit (1..200)"})
				return
			}
			filter.Limit = n
		}
		if fStr := q.Get("from"); fStr != "" {
			t, err := time.Parse(time.RFC3339Nano, fStr)
			if err != nil {
				respondAPI(w, 400, map[string]string{"error": "invalid from timestamp"})
				return
			}
			filter.From = &t
		}
		if tStr := q.Get("to"); tStr != "" {
			t, err := time.Parse(time.RFC3339Nano, tStr)
			if err != nil {
				respondAPI(w, 400, map[string]string{"error": "invalid to timestamp"})
				return
			}
			filter.To = &t
		}
		if filter.From != nil && filter.To != nil && !filter.From.Before(*filter.To) {
			respondAPI(w, 400, map[string]string{"error": "from must be strictly before to"})
			return
		}
		page, err := v2ingest.ListDiagnosticHistory(r.Context(), h.db, assetID, filter)
		if err != nil {
			if err.Error() == "invalid cursor" || err.Error() == "invalid cursor format" || err.Error() == "invalid cursor timestamp" || err.Error() == "invalid cursor id" {
				respondAPI(w, 400, map[string]string{"error": "invalid cursor"})
				return
			}
			respondAPI(w, 503, map[string]string{"error": "database unavailable"})
			return
		}
		respondAPI(w, 200, page)
	})

	// R-F01 F5: Server-side filtered, cursor-paginated alarm instances (>100 safe) & authorized ACK.
	api.HandleFunc("GET /api/v1/alarm-instances", func(w http.ResponseWriter, r *http.Request) {
		scopes, err := h.scopes(r)
		if err != nil {
			respondAPI(w, 503, map[string]string{"error": "authorization unavailable"})
			return
		}
		var projectIDs []string
		if scopes != nil {
			projectIDs = make([]string, 0, len(scopes))
			for pid := range scopes {
				projectIDs = append(projectIDs, pid)
			}
		}
		q := r.URL.Query()
		filter := alarm.InstanceFilter{
			ProjectIDs: projectIDs,
			AssetID:    q.Get("assetId"),
			State:      q.Get("state"),
			Severity:   q.Get("severity"),
			SourceMode: q.Get("sourceMode"),
			Cursor:     q.Get("cursor"),
		}
		if filter.State != "" && filter.State != "ACTIVE" && filter.State != "CLEARED" {
			respondAPI(w, 400, map[string]string{"error": "invalid state"})
			return
		}
		if filter.Severity != "" && filter.Severity != "INFO" && filter.Severity != "WARNING" && filter.Severity != "CRITICAL" {
			respondAPI(w, 400, map[string]string{"error": "invalid severity"})
			return
		}
		if filter.SourceMode != "" && filter.SourceMode != "REAL" && filter.SourceMode != "SIMULATION" && filter.SourceMode != "TEST" {
			respondAPI(w, 400, map[string]string{"error": "invalid sourceMode"})
			return
		}
		if lStr := q.Get("limit"); lStr != "" {
			n, err := strconv.Atoi(lStr)
			if err != nil || n < 1 || n > 200 {
				respondAPI(w, 400, map[string]string{"error": "invalid limit (1..200)"})
				return
			}
			filter.Limit = n
		}
		if fStr := q.Get("from"); fStr != "" {
			t, err := time.Parse(time.RFC3339Nano, fStr)
			if err != nil {
				respondAPI(w, 400, map[string]string{"error": "invalid from"})
				return
			}
			filter.From = &t
		}
		if tStr := q.Get("to"); tStr != "" {
			t, err := time.Parse(time.RFC3339Nano, tStr)
			if err != nil {
				respondAPI(w, 400, map[string]string{"error": "invalid to"})
				return
			}
			filter.To = &t
		}
		page, err := alarm.ListInstances(r.Context(), h.db, filter)
		if err != nil {
			if errors.Is(err, alarm.ErrInvalidInput) {
				respondAPI(w, 400, map[string]string{"error": "invalid cursor"})
				return
			}
			respondAPI(w, 503, map[string]string{"error": "database unavailable"})
			return
		}
		respondAPI(w, 200, page)
	})

	api.HandleFunc("POST /api/v1/alarm-instances/{id}/ack", func(w http.ResponseWriter, r *http.Request) {
		inst, err := alarm.GetInstance(r.Context(), h.db, r.PathValue("id"))
		if err != nil {
			h.deny(w, r, 404, "", "", "alarm_instance_scope")
			return
		}
		if !h.authorizeProjectCapability(w, r, inst.ProjectID, identity.CapMaintenanceWrite) {
			return
		}
		version, ok := ifMatchVersion(r)
		if !ok {
			respondAPI(w, 428, map[string]string{"error": "precondition required"})
			return
		}
		var in struct {
			Note string `json:"note"`
		}
		if err := decodeStrict(r, &in); err != nil {
			respondAPI(w, 400, map[string]string{"error": "invalid body"})
			return
		}
		actor := currentPrincipal(r).user
		if actor == "" {
			actor = "dev-operator"
		}
		updated, err := alarm.AcknowledgeInstance(r.Context(), h.db, inst.ID, version, in.Note, actor, requestID(r), time.Now().UTC())
		if err != nil {
			switch {
			case errors.Is(err, alarm.ErrInstanceConflict):
				respondAPI(w, 409, map[string]string{"error": err.Error()})
			case errors.Is(err, alarm.ErrInvalidInput):
				respondAPI(w, 400, map[string]string{"error": err.Error()})
			default:
				respondAPI(w, 503, map[string]string{"error": "database unavailable"})
			}
			return
		}
		respondAPI(w, 200, updated)
	})
}
