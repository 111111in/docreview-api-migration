package provider

import (
	"encoding/json"
	"net/http"
	"slices"
)

const searchFilter = "eventTypes"
const includeContent = "withContent"

func Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/app/{app_id}/msg/search", func(w http.ResponseWriter, r *http.Request) {
		respond(w, r, searchFilter, includeContent)
	})
	mux.HandleFunc("POST /api/v1/app/{app_id}/exports", func(w http.ResponseWriter, r *http.Request) {
		respond(w, r, "event_types", "")
	})
	return mux
}

func respond(w http.ResponseWriter, r *http.Request, filterKey, contentKey string) {
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	var filter []string
	if value := body[filterKey]; value != nil {
		if err := json.Unmarshal(value, &filter); err != nil {
			http.Error(w, "invalid filter", http.StatusBadRequest)
			return
		}
	}
	var withContent bool
	if value := body[contentKey]; value != nil {
		if err := json.Unmarshal(value, &withContent); err != nil {
			http.Error(w, "invalid content option", http.StatusBadRequest)
			return
		}
	}
	var events []string
	for _, event := range []string{"invoice.paid", "invoice.cancelled"} {
		if len(filter) == 0 || slices.Contains(filter, event) {
			events = append(events, event)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Events      []string
		WithContent bool
	}{events, withContent})
}
