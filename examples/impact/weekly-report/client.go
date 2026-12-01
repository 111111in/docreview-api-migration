package weeklyreport

import (
	"bytes"
	"context"
	json "encoding/json"
	h "net/http"
)

type Result struct {
	Events      []string
	WithContent bool
}

func Search(ctx context.Context, client *h.Client, svixURL string, events []string, include bool) (Result, error) {
	payload, err := json.Marshal(struct {
		Events  []string `json:"event_types,omitempty"`
		Include bool     `json:"with_content" db:"with_content"`
	}{Events: events, Include: include})
	if err != nil {
		return Result{}, err
	}
	req, err := h.NewRequestWithContext(ctx, h.MethodPost, svixURL+"/api/v1/app/app_demo/msg/search", bytes.NewReader(payload))
	if err != nil {
		return Result{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	var result Result
	err = json.NewDecoder(resp.Body).Decode(&result)
	return result, err
}

func RawSearchRequest(ctx context.Context, svixURL string, body []byte) (*h.Request, error) {
	return h.NewRequestWithContext(ctx, h.MethodPost, svixURL+"/api/v1/app/app_demo/msg/search", bytes.NewReader(body))
}
