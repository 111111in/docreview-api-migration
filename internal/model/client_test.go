package model

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"docreview/internal/document"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func completion(t *testing.T, reply message) *http.Response {
	t.Helper()
	body, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": reply}}})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}
}

func TestModelEndpointMustStayOnLoopback(t *testing.T) {
	for _, endpoint := range []string{"https://model.example.test/v1/chat/completions", "http://192.0.2.1/v1", "http://localhost.example.test/v1"} {
		if _, err := New(endpoint, "model", ""); err == nil {
			t.Fatalf("accepted non-loopback endpoint %s", endpoint)
		}
	}
	for _, endpoint := range []string{"http://127.0.0.1:11434/v1", "https://localhost:11434/v1", "http://[::1]:11434/v1"} {
		if _, err := New(endpoint, "model", ""); err != nil {
			t.Fatalf("rejected loopback endpoint %s: %v", endpoint, err)
		}
	}
}

func TestModelToolDecisionMustBeGrounded(t *testing.T) {
	for _, expression := range []struct {
		name, key, quote string
		valid            bool
	}{
		{"supported", "POST /cards/commute", "Public transit card", true},
		{"uninspected", "POST /cards/parking", "Public transit card", false},
		{"fabricated evidence", "POST /cards/commute", "Invented route", false},
	} {
		t.Run(expression.name, func(t *testing.T) {
			client, err := New("http://127.0.0.1:12345/v1/chat/completions", "fixture-model", "")
			if err != nil {
				t.Fatal(err)
			}
			call := 0
			client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				call++
				var payload struct{ Messages []message }
				if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if call == 1 {
					if len(payload.Messages) != 2 {
						t.Fatalf("initial request had %d messages", len(payload.Messages))
					}
					return completion(t, message{ToolCalls: []toolCall{
						{ID: "tool-1", Type: "function", Function: function{"read_operation", `{"operation":"POST /cards/commute"}`}},
					}}), nil
				}
				last := payload.Messages[len(payload.Messages)-1]
				if last.Role != "tool" || last.ToolID != "tool-1" || !strings.Contains(last.Content, "issueCommuteCard") {
					t.Fatalf("unexpected tool result: %+v", last)
				}
				answer, err := json.Marshal(map[string]string{"operation": expression.key, "evidence": expression.quote})
				if err != nil {
					t.Fatal(err)
				}
				return completion(t, message{Content: string(answer)}), nil
			})
			decision, err := client.Resolve(t.Context(), Input{
				Section: []string{"Public transit card"},
				Candidates: []document.Candidate{
					{Key: "POST /cards/commute", OperationID: "issueCommuteCard"},
					{Key: "POST /cards/parking", OperationID: "issueParkingCard"},
				},
			})
			if expression.valid && (err != nil || decision.Operation != expression.key || decision.Evidence != expression.quote) {
				t.Fatalf("expected grounded selection, got %+v (%v)", decision, err)
			}
			if !expression.valid && (err == nil || decision.Operation != "") {
				t.Fatalf("expected abstention, got %+v (%v)", decision, err)
			}
			if decision.Requests != 2 || len(decision.Tools) != 1 {
				t.Fatalf("wrong tool trace: %+v", decision)
			}
		})
	}
}
